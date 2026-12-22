# Moving forge-wingman's Firestore data into one database

`runner firestore-copy` copies every document, with the same ids and every
subcollection, from one Firestore database of the project into another. It is
a manual operator action and is safe to repeat.

## What it writes and never writes

- It writes only the destination (`-to`), each document with a full overwrite
  (`Set`), in bulk-writer chunks of at most 400 documents.
- It never writes the source, and it never deletes anything, in either
  database. A document already in the destination that the source lacks stays,
  and the verification then fails on it when it is at a path the source has, so
  a destination must start empty or hold only copies from an earlier run.
  Verification walks the source's paths, so a destination-only subcollection
  is not seen.
- A document holding only subcollections (no fields of its own) is walked for
  its subcollections and not created itself.
- Reference-type fields would point at the source database and NaN numbers
  never compare equal; the collections copied here hold neither, and the
  command does not check for them.

## Order

The owner does not use the surface and starts no pull requests during the
window (steps a to g).

a. Quiesce the writers. A Linear delivery the webhook refuses in the window
   may be lost: after the resume, delegate again any ticket with no
   `webhookWoke` log line.

   ```
   gcloud run services update forge-wingman-webhook --ingress=internal --region=us-central1 --project=forge-wingman
   ```

   ```
   gcloud scheduler jobs pause forge-wingman-dispatcher --location us-central1 --project forge-wingman
   ```

b. Confirm quiet: no dispatcher execution running, no reservation in
   `settings/ledger` (`dispatch/ledger` before the dispatch reshape), and no workflow run in progress.

   ```
   gcloud run jobs executions list --job=forge-wingman-dispatcher --region=us-central1 --project=forge-wingman --limit=5
   ```

   ```
   gh run list --repo alvintoh/forge-wingman --status in_progress
   ```

c. Dry run, then the live copy of `(default)`, then of `owner`, into
   `forge-wingman` (commands below). Check the output.
d. Merge the cutover PR and wait for `deploy-surface` and `deploy-dispatcher`
   to be green.
e. Rebuild and deploy the webhook, which no workflow deploys. Build and push
   the image for linux/amd64:

   ```
   docker buildx build --platform linux/amd64 --build-arg CMD=webhook --build-arg COMMIT_SHA=$(git rev-parse HEAD) -t us-central1-docker.pkg.dev/forge-wingman/forge-wingman/webhook:<sha> --push .
   ```

   Read its digest with
   `docker buildx imagetools inspect us-central1-docker.pkg.dev/forge-wingman/forge-wingman/webhook:<sha>`,
   then plan and apply `-target=google_cloud_run_v2_service.webhook` from a
   saved plan (`-out`), with the live dispatcher and surface images and the
   new webhook digest, as in `infra/README.md` (the targeted-apply pattern
   with `V=(...)`). The apply also restores the ingress to its configured
   value. Check the new revision is Ready and serving the new image.
f. Re-check quiet exactly as in step b. Then `tofu plan -out` the IAM
   targets (the runner, webhook, plans-refresh, pr-review, dispatcher and
   surface datastore bindings), read it (binding replacements only, no
   database change), and apply that saved plan.
g. Resume the scheduler:

   ```
   gcloud scheduler jobs resume forge-wingman-dispatcher --location us-central1 --project forge-wingman
   ```

   Wait one poll and read the dispatcher log for a clean poll; delegate
   nothing yet. Then compare counts: run the dry run with
   `-from '(default)' -to forge-wingman` (the source counts), and again with
   `-from forge-wingman -to '(default)'` (the destination's own counts, which
   is the check, since the command only counts what it reads); each
   collection's count must match. Counts do not show values, so also read
   back the allowlist and phase state on the surface, the runs-per-repo cap
   and the review WIP, and compare them with what they were before the
   window.
h. Leave `(default)` and `owner` untouched for the retire ticket.

## Commands

Dry run:

```
WINGMAN_ACCOUNT=alvintoh GITHUB_REPOSITORY_OWNER=alvintoh GOOGLE_CLOUD_PROJECT=forge-wingman go run ./cmd/runner firestore-copy -from '(default)' -to forge-wingman -dry-run
```

Live copy, one source at a time. The two sources share no root collection
name (the project's collections were listed on 2026-12-21: `(default)` holds
`dispatch`, `linear_projects`, `project_phases`, `provider_plans`, `providers`,
`repo_reach` and `runs`; `owner` holds `projects` and `settings`), so the
second copy adds to the first and verification of each passes. Re-list both
before copying; if a name now appears in both, stop, because the second copy
would overwrite the first's documents.

```
WINGMAN_ACCOUNT=alvintoh GITHUB_REPOSITORY_OWNER=alvintoh GOOGLE_CLOUD_PROJECT=forge-wingman go run ./cmd/runner firestore-copy -from '(default)' -to forge-wingman
```

```
WINGMAN_ACCOUNT=alvintoh GITHUB_REPOSITORY_OWNER=alvintoh GOOGLE_CLOUD_PROJECT=forge-wingman go run ./cmd/runner firestore-copy -from owner -to forge-wingman
```

`-collections a,b,c` limits the copy to those root collections; without it
every root collection of `-from` is copied. `-from` and `-to` must differ, and
`(default)` is the name of the default database.

## Reading the output

- One `firestoreCopyPath` line per collection path, subcollections included,
  with its `documents` count.
- A final `firestoreCopied` line: `from`, `to`, `collections` (paths walked),
  `documents` (total), `dryRun`, and `verified`. `verified=true` means every
  path has the same document count and equal data in both databases; a dry run
  logs `verified=false` because it checks nothing.
- A failed verification exits non-zero with an error naming the path, such as
  `runs/abc: missing from the destination`, listing the first ten problems.
  Compare the live run's counts against the dry run's.

## Undo

The source is never touched, so nothing needs restoring: leave the services
on the source database and stop. To retry, run the live command again; it
overwrites the same documents and changes nothing already copied. To discard
the destination's data, delete it in the console yourself; the command never
does.

## Retired databases (2026-12-22)

`(default)` and `owner` were exported before they were deleted, and the databases and their four
indexes are gone from `infra/firestore.tf`. The exports hold 702 and 5 documents.

| Database | Export |
|---|---|
| `(default)` | `gs://forge-wingman-firestore-exports/2026-12-22/default` |
| `owner` | `gs://forge-wingman-firestore-exports/2026-12-22/owner` |

To restore one, create a database of that name, then import it:

```
gcloud firestore import gs://forge-wingman-firestore-exports/2026-12-22/default --database=<name> --project=forge-wingman
```

Restoring is a new decision, not an undo: every identity's binding now names only `forge-wingman`.
An export carries documents, not index definitions: recreate the four `runs` indexes from `infra/firestore.tf` on the restored database before any query runs.
