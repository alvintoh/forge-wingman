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

1. Create the destination database with `tofu apply` (done).
2. Dry run: counts only, writes nothing.
3. Pause the dispatcher scheduler and confirm no run is in flight, so nothing
   writes the source during the copy:
   `gcloud scheduler jobs pause forge-wingman-dispatcher --location us-central1`
4. Live copy of `(default)`, then of `owner`. Each re-reads both databases
   afterwards and fails on any count or data difference.
5. Check the output (below).
6. Merge the code cutover (every service opens `forge-wingman`).
7. Deploy the surface and the dispatcher, and wait until both are green.
8. `tofu apply` the IAM allowlist from a saved plan: the runner, webhook,
   plans-refresh and pr-review bindings then name only `forge-wingman`.
9. Resume the scheduler:
   `gcloud scheduler jobs resume forge-wingman-dispatcher --location us-central1`
10. Read back: a poll logs on the new database, and the surface shows the
    owner's settings and projects.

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
