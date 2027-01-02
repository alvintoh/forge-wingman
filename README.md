# Forge Wingman

An unattended delivery tool: it picks up Linear tickets delegated to it, plans and
builds each one in an isolated run, and leaves a pull request for review.

**The design lives in `docs/tech-design-v1.md` and `docs/adr/`.** They are copied here from the
forge-vault vault, which is where they are edited — never edit them in this repo.

## Use

Hand a ticket over by **delegating it to the Forge Wingman app in Linear**. An app
cannot be an assignee, so delegation is the trigger and the human assignee is left
intact.

The runner reads only the issue's **title and description**, never its comments.
A plan agreed in a comment has to be copied into the description before
delegating, or the run plans without it.

The ticket needs a repo label, may carry a size label, and may name the models
its phases run on with three optional ones:

| Label | Value |
|---|---|
| a size label | `size:S`, `size:M` or `size:L`, hand-set, and always used over the sizer below; nothing reads the issue's own estimate |
| a repo label | `repo:owner/name`, naming a repository the dispatcher is allowed to run in |
| a model label | `model:provider/model`, the build model — overrides the default in `internal/runner/models.json` |
| a review model label | `review-model:provider/model`, the pre-PR review model — overrides the `review_models` default in `run.yml` |
| a plan model label | `plan-model:provider/model,…`, the plan phase's models, comma-separated in order (the first is the main model, the rest backups) — overrides the `plan_models` default in `run.yml` |

A model label wins over the run workflow's own `workflow_dispatch` input,
which in turn wins over the default. A review model equal to the build model
is refused — the review is never the builder checking its own work — so a
review model naming the default build model, or a build model naming the
default review model, is refused too.

`size:XL` is a fourth value the dispatcher recognises and refuses. One run is not
measured to carry it, so it is held above the ceiling rather than rejected as
unreadable.

A ticket with no size label is sized from its own title and description
(`internal/dispatcher/sizer.go`): the number of acceptance criteria, and one
doubt each for a title without a single-layer prefix (`[BE]`, `[FE]`, `[INFRA]`,
`[OPS]`), each of schema, API, auth and money the title or criteria name, and
criteria naming two or more modules. Doubt picks the larger size: S needs at most
4 criteria and no doubt, M at most 4 with one doubt or at most 6 with none, and
everything else is L, which plans and waits for the owner's merge. No criteria to
count reads as L, and more than 12 is above the ceiling. The run record's
`sized_by` says which sized it: `linear-label` or `deterministic`. To read the
size and reason before the run exists, `runner size -ticket-file <path>` prints
them, one per line, from the ticket file alone: no store and no environment. A
ticket a size label sized says so on a further line, since the label overrides
the sizer, and the file need not carry a size at all.

Without a repo label the ticket is refused rather than queued, and the reason is
recorded against it in the store as `rejected_tickets/<identifier>`:
`size-unknown` for a size label that is not `S`, `M` or `L`,
`size-above-ceiling` for an `XL` label or a ticket the sizer puts above `L`,
with its signals in the detail, `no-repository` for no repo label,
`repository-not-allowlisted` for a repo not listed in the owner database, and `ticket-invalid` for a
ticket that fails its own checks. A model a run may not use is refused the
same way: `model-malformed` for a label that is not `provider/model` (or a
plan list with an empty or repeated entry), `review-model-is-build-model` for
a review model equal to the build model, `model-provider-not-a-plan` for a
provider that is not a plan in `internal/providers/providers.json`,
`model-provider-unconfigured` for a provider with no plan record with its
billing recorded, and
`model-per-token-not-opted-in` for a per-token provider the owner has not
opted in.

GitHub refuses a push that changes a file under `.github/workflows/` unless its token carries
the App's `workflows` permission, and a run's does not. A build on a repository whose checks file
lists `held_workflows` is the one exception (below). After the build round and each fix round
the run therefore puts those files back to its base and keeps the rest; the PR body names
each one and quotes the dropped lines, so the owner makes that edit by hand
(`infra/README.md`). A fix round runs after the body is written, so what it drops is named in
one comment on the pull request instead. A run that changed nothing else stops with `workflow-change`. A push
GitHub still refuses is named `workflow-push-refused` by the pr job and fix-push, with
GitHub's own line as the detail, and pushes nothing.

A build that stops with `agent-no-progress` after changing files gets one second try before
its pull request opens. The run checks the edits it left, then starts a fresh agent session
on them, given the ticket, the plan's files, the edits so far, why the first try stopped and
the gate they fail at. The try runs in the same job and inside the same 90-minute build
budget, so it starts only while 15 minutes of that are left. One that finishes goes through
the same checks, review and repair as any build. One that stops for any reason, leaves
nothing to check, or fails its checks at an earlier gate than the first try's edits did is
dropped: the first try's edits, committed before the second one ran, are what the pull
request holds, and it opens as a draft that keeps the stop. There is no third try, and a
build that stopped for any other reason gets no second one. The pull request and the run
record (`second_try`) say how the try ended and what it cost, or why none started.

A run that stops on a known transient infrastructure fault — a read the Go module
proxy could not serve, a network timeout, or a runner lost mid-job — is requeued by
the dispatcher itself, up to two attempts. The runner
records the class when the stop's recorded detail names one of those faults, and for
a stop that means a job failed outside the code (setup, the worktree, the PR job, or
no readable summary) it reads the failed job's own log tail as well; each automatic attempt is
recorded with the class it was made for. A claim the sweep
abandons is never classed: it is as likely cancelled by the owner as lost. The requeue only returns the run to the
queue, so the budget ceilings, the review WIP limit and the circuit breaker hold it
exactly as they hold a first attempt. Any other stop — an agent timeout, a failing
gate, a plan the agent could not produce — is never requeued on its own, and neither
is a run that has used its two attempts: it stays as it stopped, with a notice naming
the run and the command that takes it further by hand.

The dispatcher looks for new tickets as soon as one is delegated: Linear's webhook
reaches `cmd/webhook`, which starts a poll at once; Cloud Run takes about 2 minutes to
start the job's container, and the poll itself takes a few seconds. Cloud Scheduler also wakes
the job on eight ticks an hour (minutes 0, 10, 15, 20, 30, 40, 45 and 50) and polls
every 15 minutes unless the owner saved 10 on the Configuration page, so a delivery that
never arrives costs one interval, not the ticket. One execution is one poll.

A run is not started while its model's peak-price window is open or would be
reached before the run finishes, so a run delegated in those hours waits out the
window: the dispatcher holds it, the run's row shows `waiting_on: peak-hours`,
and the next poll starts it once the window has passed, unattended. The windows
are the model's `peak` in `internal/providers/providers.json`, so a model whose
rate carries none is never held.

Two modes decide it: `off-peak-only`, the default above, and `always`, which
starts a run at any hour. `runner peak-mode` prints the mode and
`runner peak-mode -mode always` sets it; `-mode off-peak-only` restores the
default. The surface's Configuration page lists which models price peak hours and
when, and carries the same switch (Avoid peak hours: on is `off-peak-only`, off is
`always`), so the mode need not be read from a terminal. The next poll reads it,
so a switch needs no redeploy —
see [Operate](#operate) for the command and the environment it needs.

The owner can stop a project without cancelling a run. A paused project's new
tickets are held, not refused: the run's row shows `waiting_on: owner-paused` and
each poll tries it again, so a resume makes it claimable with no re-delegation. A
ticket whose plan stage has settled still claims its build, and every run already
in flight runs to its end. The project reads stopping while any of its runs is in
flight and stopped when none is; another project is unaffected. The pause is the
`paused` and `paused_at` fields of the project's document in the owner database,
and a pause that cannot be read holds every project.

Each poll the dispatcher reads Linear once for every listed project and writes a
snapshot to `project_phases/<project>` in the default database: the project's phases
(the current one is the first not fully done), the current phase's runs in flight with
their stage, its queued tickets and how many wait on a blocker, the tickets a start would delegate and how many wait on one,
`also_starts`, the blockers beyond those that then start too, and `waiting`,
each blocked ticket of the current phase with one blocker, the reason it is still open and
whether that needs the owner (`docs/tech-design-v1.md` lists the reasons). A
Linear read that fails writes an unreadable snapshot with its reason and time and
delegates nothing. The same poll writes the names of the Linear projects it reads to
`linear_projects/current` in that database, so the dialog that adds a project offers
them without a Linear credential; a read that fails leaves the last record in place.
`GET /api/projects` lists the projects newest-activity first, each
with its snapshot, reach, queue load, last activity and two settings: `auto_merge`, the
project's saved choice (`null` when the choices cannot be read), and `clear_blockers`, true
until the owner saves it off. `POST /api/projects/settings`
`{repository, auto_merge?, clear_blockers?}` saves the settings it names and answers with
both: the auto-merge choice where `runner auto-merge -repo` saves it, and `clear_blockers`
on the project's owner-database document. While `clear_blockers` is on, paused or not,
each poll marks Done an open ticket of that project once its run's pull request has merged
and nothing is left to check; `docs/tech-design-v1.md` gives the rule. A ticket a poll has
seen Done is never moved again, so one the owner reopens stays open, and `wingman:hold` keeps
one open. While `clear_blockers` is on and the project is not paused, each poll also delegates
the blockers, direct and indirect, of every waiting ticket the owner or a start handed over,
unless `wingman:hold` pauses the chain. `blocker_starts/<ticket>` records whether the owner or
the poll handed a ticket over; one the owner takes back is not delegated again. `POST /api/projects/start`
`{repository, phase}` records a start request on the project's owner-database document
(`start_phase`, `start_requested_at`) and delegates nothing. The next poll delegates the
eligible tickets of the current phase, only if it is still the phase named, and clears the
request, or records why it refused in `start_refusal`. The surface holds no Linear credential.
`GET /api/projects/options` answers the recorded Linear project names less those that
already have a listed repository, and `POST /api/projects/add` `{linear_project, repository}`
lists a project by creating its document in the owner database, which is all it writes: a
repository already listed, or a Linear project that already has one, is refused with 409. The
project reads `checking` until the dispatcher's next poll has tried to read the repository.
`POST /api/projects/remove` `{repository}` unlists the project as `runner project-remove` does,
deleting its document and so its pause and `clear_blockers`, and answers 404 when no listed project names the
repository. Each poll holds a queued run whose repository is no longer listed (logged as
`runHeldUnlisted`) until the project is added again. A run already claimed runs to its end, as
does the build of a ticket planned as its own stage; a run sent back to the queue (a retry, or a
claim released after its dispatch failed) is held like any other.

## Operate

These subcommands run from a local checkout against the store itself, for the
actions a run's workflow must not take on its own. Each needs the same three
variables:

```sh
export GOOGLE_CLOUD_PROJECT=<project>   # the store's project
export WINGMAN_ACCOUNT=<owner>          # the account every run acts for
export GITHUB_REPOSITORY_OWNER=<owner>  # the account the repository belongs to
```

| Command | What it does |
|---|---|
| `runner enable-provider -provider <name>` | admits a halted provider back to dispatch |
| `runner reset-breaker` | clears the breaker a systemic stop tripped, admitting dispatch again |
| `runner peak-mode [-mode off-peak-only\|always]` | prints the peak mode, or sets whether a run waits out its model's peak-price hours |
| `runner requeue -run-id <id> [-replan]` | returns a stopped, abandoned or withdrawn run to the queue for another attempt; a requeued run whose ticket is not delegated to the runner is withdrawn again by the next poll, so delegate the ticket first; with `-replan` a planned or queued run still to be dispatched is accepted too, it plans the run again from the ticket as it reads now, and a run naming a pull request is replanned only once `GH_TOKEN` reads that pull request closed or merged |
| `runner backfill-queued-at [-dry-run]` | stamps `queued_at` on the queued and planned runs written before the field existed |
| `runner plan-define -provider <name> …` | records a provider plan's price, billing, limit behaviour, pages and harnesses |
| `runner plan-optin -provider <name> [-private]` | records the owner's consent to a per-token provider's spend, or with `-private` to private repositories' runs on its free tier |
| `runner plan-verdict -provider <name> …` | records the verdict on a plan's terms with its wording and source |
| `runner plan-reply -provider <name> …` | records a vendor reply and the verdict it leads to |
| `runner plan-list` | prints every plan side by side, flagging the ones to look at, then each plan's latest ranking against its escalation ladder: rung 1 against the top ranked model per size, the other rungs by their place in the ranking |

Read-only: `plan-list` only reads, and `peak-mode` without `-mode` and `backfill-queued-at -dry-run` write nothing, so
they are safe to run against the store to look. Every other command above writes to it.
All refuse an account that is not the repository's owner, which guards against the wrong
account by mistake only: Firestore IAM decides who may write.

## Shape

One repository, one product, two projects — the Go module and `web/` — and four
deployables sharing one store. The projects share no packages across the language
line, so there is no workspace and no `apps/` level:

| Path | Deployable | Trigger |
|---|---|---|
| `cmd/dispatcher` | Cloud Run job | the webhook, and Cloud Scheduler (eight ticks an hour; polls every 15 min, or 10 when saved) |
| `cmd/webhook` | public Cloud Run service; Linear's signature is the gate | Linear's agent-session webhook |
| `cmd/runner` | Go binary in a per-repo GitHub Actions workflow | dispatched per run |
| `cmd/surface` | Cloud Run service behind IAP, serving `web/` | HTTP |
| `web/` | Vite + React + TanStack Router/Form SPA, embedded in `surface` | — |

## Deploy

See [`infra/README.md`](infra/README.md) for deployment steps and infrastructure details.

## Develop

```sh
cd web && bun install     # once
make dev                  # backend :8080 + frontend http://localhost:5173, Ctrl-C stops both
make ui                   # the same, in a process-compose UI: a pane per process
```

For the single binary exactly as it ships: `cd web && bun run build && cd .. && WINGMAN_LOCAL_DEV=1 go run ./cmd/surface`,
then http://localhost:8080. Without `WINGMAN_LOCAL_DEV=1` the surface refuses every request that lacks
IAP's signed assertion, which only IAP can produce. With it, every request is signed in as
`dev@localhost`, or as `WINGMAN_LOCAL_DEV_EMAIL` when that is set. `make ui` needs `brew install f1bonacc1/tap/process-compose`.

## Checks

The store tests and the runner's record tests run against a Firestore emulator and
skip unless `FIRESTORE_EMULATOR_HOST` is set, so a green `make check` on a fresh
clone runs the gate but not those tests. Start the emulator the way CI does, then
run the gate against it:

```sh
docker run -d --rm -p 8080:8080 \
  gcr.io/google.com/cloudsdktool/google-cloud-cli:586.0.0-emulators@sha256:7617d937e9360d769de4ef66266a8caae503c1dbbd050c93404d3f30045c5125 \
  gcloud emulators firestore start --host-port=0.0.0.0:8080
until curl -fs http://localhost:8080 >/dev/null; do sleep 2; done
FIRESTORE_EMULATOR_HOST=localhost:8080 make check
```

The loop waits for the emulator to answer, as CI does before its tests. The frontend has
its own check:

```sh
cd web && bun run lint && bun run fmt:check && bun run build
```

A run checks its own work before its pull request opens. By default it runs those Go
gates and, when its diff touches `web/`, the frontend check after them, so it fails
wherever CI's `web` job would.

A repository names its own gates in `.wingman/checks.json`, whose `gates` replace those defaults.
A file may leave `gates` out and hold only `protected`, `migrations`, `held_workflows`,
`merge_checks` or `generated`, and the defaults then run exactly as with no file:

- The file is read from the starting commit, never from the run's branch. An invalid file
  stops the plan, build or rebase repair before any model runs, and the log names
  `checks-config-invalid` and the rule it broke. A rebase repair reads the file from the
  trusted base commit it rebases onto, never the branch, and runs its gates and services;
  without configured gates it runs the fixed Go repair gates, and its gates may use whatever
  the repair's 22-minute limit has left. A failing gate names itself and writes no bundle, and
  the repair's time limit names itself when it runs out.
- `runner rebase-repair -gate <name> -gate-output <text>` fixes a failing gate on the run's
  branch instead of rebasing it. The agent gets up to two rounds, and after each the format
  command, generate command and gates run as in a build: those of the checks file in the
  `main` commit the branch started from, or the default gates without one. It writes the
  bundle only when every gate passes, and otherwise says whether its rounds or a time limit
  ran out: 22 minutes in all, of which each round keeps at least 5 for its gates, or the time
  the gates before it took. Gates of about 11 minutes, as this repository's are, leave room for
  one round. It refuses
  an empty flag, a repair that touches a file the build did not, a protected path, a migration,
  the checks file or a workflow, and a pass whose gates changed a file. It removes the git-ignored files
  a round leaves before the gates run. Cut the output to under 128 KiB, the most Linux passes
  in one argument. Like a rebase repair, it refuses to start beside a GitHub token and uploads
  each call's transcript, under the `gate-repair` phase; neither adds its agent cost to the
  run record.
- A pull request that conflicts with `main` after it opened is repaired too. Each poll starts one
  rebase repair, as `run.yml` at `stage: repair`, of a runner's pull request that is open, not a
  draft and conflicting, while its ticket is still delegated and not on hold. It waits wherever any
  other dispatch would: a paused project, the runs in flight, a spent budget or minutes. The branch
  is replayed onto `main` and pushed only if its head has not moved, so the pull request's checks
  and review run again; the run's record is not changed.
  - A pull request gets at most 2 repairs, counted in `pull_repairs/<repository>#<number>` before
    each is dispatched. A third conflict raises a notice.
  - A branch holding a commit a person made, or any change under `.github/`, is never pushed to,
    and a notice says so once. GitHub's own update of the branch from `main`, whoever pressed the
    button, is not a person's commit: GitHub must have signed it, and it must hold exactly what a
    clean merge of a commit on `main` gives.
  - A conflict in a protected path or a migration is refused before an agent runs. That, or a
    person's commit the repair finds, raises a notice once, and the same head is not tried again.
  - The push refuses a file the pull request did not already change, and any file that reads
    differently from a plain merge of `main` unless it conflicted or the checks file generates it. It
    also refuses a file turned into a symlink or a submodule.
  - Auto-merge is withdrawn before the push, and nothing is pushed while it is still requested. The
    pull request then gets a comment naming the files an agent resolved.
- The gates run in the file's order and stop at the first failure. Each command is a list,
  run without a shell. One round of them may take 22 minutes in all; a gate still running
  then has failed.
- A gate's `dir` must be a real directory. If the branch deletes it or puts a symlink in its
  place, that gate fails.
- A configured gate gets no formatter pass unless the file has a `format` command, and no
  repair round. A branch that changes the file waits for the owner.
- `"protected": ["infra"]`, with or without `gates`, lists up to 50 paths a run may change only with the
  owner's review. A pull request that adds, edits, deletes or renames anything at or under one
  waits for the owner and names it, and a fix round's commit that does is not pushed
  (`protected-path`). The list on the starting commit applies, so a branch cannot lift it, and
  a path added to main's list later binds only runs started after it. The check judges the
  branch as the run built it, so a rename on main during the run can still carry an edit into a
  protected path.
  Every file under `.github/`, in any letter case, waits for the owner the same way in every
  repository, with no entry and even with no checks file or an unreadable one. A fix round may
  still push there; the review that follows then holds the merge.
  Entries are plain relative paths of up to 200 characters, matched byte for byte: `./infra/`
  means `infra` and `.` means the whole repository. An empty entry, an absolute path, one that
  leaves the repository, whitespace at either end, a control character, invalid UTF-8, `\`, `*`
  and `?` are refused; `[` is allowed.
- `"migrations": "db/migrations"`, with or without `gates`, names the folder of the repository's
  Postgres migrations. The path follows `protected`'s rules and cannot be `.`. A pull request
  waits for the owner when it changes a migration `main` already has, or adds one that is not
  known to only add things, and it names the file and the statement:
  - These pass: `CREATE TABLE` with its columns written out, `CREATE [UNIQUE] INDEX`, `SEQUENCE`
    and `TYPE`; `ALTER TABLE` where every action is an `ADD` or `ALTER COLUMN … SET DEFAULT`;
    `ALTER TYPE … ADD VALUE`; `INSERT … VALUES`, with at most `ON CONFLICT DO NOTHING`;
    `COMMENT ON`; `BEGIN`, `COMMIT`; and setting `lock_timeout` or `statement_timeout`.
  - Everything else waits, harmless or not: `DROP`, `DELETE`, `UPDATE`, a type change, dropping a
    constraint, `CREATE OR REPLACE`, `CREATE SCHEMA`, `VIEW` and `EXTENSION`, a table
    copied with `LIKE`, `DO` and functions, rows or values read by a query, rows for a `pg_`
    table, a foreign key added to an existing table with `ON DELETE CASCADE` or `SET NULL`, and an
    `INSERT`, `ALTER TABLE`, `CREATE TABLE` or `CREATE INDEX` that calls a function outside a short
    list of built-in ones.
  - So does what cannot be read for certain: `$`, `#`, a backslash or a letter outside ASCII
    outside quotes, an `E''` string, a quote or comment left open, a file over 512 KiB, a symlink,
    and a file whose text is not SQL.
  - Known limit: a function the database already has can still run through a custom operator, a
    domain's check, `row.function`, a function that shares a listed name, or a table's own triggers
    and defaults. A pull request cannot create a function, operator, domain or trigger without
    waiting.
  - A rollback is not judged. It is what follows `-- +goose Down` or `-- migrate:down` (dbmate),
    spelled exactly so at the start of a line, below the same tool's `Up` marker, or a new
    golang-migrate `.down.sql` file. Any other `Down` comment hides nothing. So the folder must be
    run by goose, dbmate or golang-migrate: a tool that runs every file would run the rollbacks.
  - A fix round or a repair may not change any migration, so neither can remove the wait.
- `"held_workflows": [".github/workflows/ci.yml"]`, with or without `gates`, names the workflow
  files that only the owner may build: those that must be able to start from a push or from a pull
  request's own copy. Without it a run puts back every edit under `.github/workflows/`. With it a
  build keeps its edit of any other workflow, and the PR body names the file and says that nothing
  has run the edit. Still put back, and quoted in the PR body: a listed file, one a listed file
  calls with `uses: ./` or `uses: $/` at any depth, a name that differs from either only in letter
  case, and anything that is not a plain file whose path the list could hold. The list is read from
  the commit the build started from, never the branch.
  - The `pr` job checks every commit again against `main`'s list (`runner workflow-push`), and only
    then mints the one token that asks the App for Workflows, for its push alone. An edit the list
    does not allow stops the run as `workflow-change`, and a file on `main` it cannot use as
    `checks-config-invalid`. No such token, or a push GitHub refuses, stops
    it as `workflow-push-refused`. Either way no PR opens, and the run's `bundle` artifact keeps the
    branch for a day.
  - A fix round still puts back every workflow edit it makes, and leaves what the branch already
    carries. A rebase repair may edit none: a workflow file that conflicts with `main`, or one the
    repair altered, stops the run as `rebase-conflict`.
  - Before you add the list, read [when the App may hold
    Workflows](infra/README.md#pull-requests-and-auto-merge).

  It holds 1 to 50 full paths under `protected`'s rules for a path, each a `.yml` or `.yaml` file
  directly in `.github/workflows/`. The name has only letters, digits, `.`, `_` and `-`, and does not
  start with `.` or `-`. An empty list is refused: leave the field out instead. So are two entries
  that differ only in letter case, and, when a run reads the file, a path that is no file in that
  commit. So a change that deletes or renames a listed workflow must update the list too.
- `"merge_checks": ["check"]`, with or without `gates`, names the repository's required checks, 1
  to 10 of them. After a review, a merge is requested only while `main`'s rules require every one of
  them, or `go` and `web` when the file is absent or names none. That step reads the file from
  `main` as it is then, not from the starting commit, and holds the merge when it cannot.
  `pr-review.yml` looks at `main`'s rules once more, for the same checks, before it asks.
- `gates`, when present, holds 1 to 10 of them. `services`, `setup`, `format` and `generate` need
  it: a file with one of those and no `gates` is invalid, as is one that repeats a top-level field.
- `"services": ["postgres"]`, beside `gates`, gives the gates a Postgres 18 server; no other
  service is accepted. Tests reach it through `TEST_DATABASE_URL`, as a superuser with no
  password. The runner chooses the image and how it starts.
- `"setup": {"argv": ["make", "tools"]}`, beside `gates`, is a command that runs once, with a
  network, before the build agent starts, for a tool the gates need and no package manager
  covers. Its `argv` has a gate's limits. A rebase repair runs it over `main`'s files before
  its configured gates and any generate command, and keeps its folder through those gates; a
  gate repair runs it over the commit the branch started from.
- `"format": {"argv": ["make", "fmt"]}`, beside `gates`, is a command that formats the code
  before each round of gates, so a badly formatted file costs no agent round. Its `argv` has a
  gate's limits, and a gate may be named `format` too.
- `"generate": {"argv": ["make", "generate"]}` with `"generated": ["*_templ.go", "web/static/app.css"]`,
  beside `gates`, is a command that rewrites the generated files the repository commits, and the
  files it may change. Its `argv` has a gate's limits, and the gate names `generate`,
  `none`, `check` and `unfinished` are reserved.
  An entry that starts with `*` matches every file whose name ends with the rest; any other is a
  path and matches itself and everything under it. The list holds up to 50 entries of up to 200
  characters, under `protected`'s rules for a path, except that `.` and `*` alone are refused, as
  is a second `*` or a `/` after one. `generate` needs at least one entry. A rebase repair runs
  `generate` after any agent round as well as after taking main's generated conflicts.

```json
{
  "gates": [{ "name": "test", "argv": ["go", "test", "./..."] }],
  "services": ["postgres"]
}
```

Each round of gates gets a new, empty Postgres, and so does each package test the guard probe
runs. It is removed when they end. It runs in a hardened container with no network, no mount
and nothing from the job's environment, and the gates join its network namespace, so loopback
is all either can reach. The image is pulled before the first model call, in up to three tries
within five minutes, and a failed pull stops the run with `checks-run`. If the server accepts
no connection within 60 seconds, or has exited when a gate fails, the run stops with
`checks-run` and names Postgres, and the agent is not told a gate failed. The database lives in
memory: its files share `/tmp`, which holds at most half the host's memory, and `/dev/shm`,
which parallel queries use, holds 64 MB. The web guard probes get no Postgres. A runner killed
outright leaves its `wingman-postgres-*`
container running until the host goes or someone removes it.

The run's `check` job runs the same file once more on the finished branch, services included, with
40 minutes for all of it. There `generate` fails if it changes any file, a listed one too, since the
branch must already hold what it writes, and `format` never runs, so a badly formatted branch
fails its format gate.

When that job names a failing gate and nothing else is wrong with the build, the run asks for one
gate repair before it opens the pull request. That covers a build whose own checks never passed,
which opens as a draft without a repair. A red build does not qualify when:

- the check job named no gate, or the gate ran out of time or printed nothing;
- the build stopped on an error, its review errored, or its commit left a repository out;
- a high review finding is open;
- the build or its branch touched a workflow, the checks file or a protected path;
- only the build's own checks failed and the check job then passed. Nothing is left to repair, and
  the pull request opens as a draft.

A second check then runs every gate on the repaired branch. If all pass, the pull request opens
ready with that branch; otherwise it opens with the build's own branch, its failing gate named. No
review has read a repair, so a repaired pull request carries `wingman:needs-owner` from the start:
a clean review takes the owner label off only where the pull request is eligible for auto-merge,
grades nothing high, changes no protected path, waiting migration or anything under `.github/`,
and had no generated files left out of its diff;
the merge then follows as usual, but a review with no verdict leaves it waiting for the owner.
Each job that reads a branch checks its
bundle against the checksum its writer reported. Either way the pull request says a repair ran, and
the run record keeps `gate_repair` (`resolved`, `rejected` when the second check
failed, `failed` when the repair wrote no branch) and its time in `durations_ms`.

`setup` runs in a hardened container of the checks image on Docker's default network, over a
read-only copy of the starting commit's files, as committed: a submodule is an empty directory
and a Git LFS file is its pointer. It sees nothing else of the job and gets no credentials. It
can write to `/tmp` and to `$HOME`, which is `/setup`; only `/setup` is kept, so a tool goes
there and a gate calls it by path, such as `/setup/bin/tool`. The image's `GOPATH`, `/go`, is
read-only, so a plain `go install` fails; this one works, here or in the repository's own script:

```json
"setup": { "argv": ["env", "GOPATH=/tmp/go", "GOCACHE=/tmp/gc", "GOBIN=/setup/bin",
  "go", "install", "golang.org/x/tools/cmd/stringer@v0.38.0"] }
```

The command and the files it runs come from `main` and have an open network. Changes to
`.wingman/checks.json` always wait for the owner; naming a script there does not make changes
to that script wait. So pin every download by checksum, and list the script in `protected`.
Use `setup` on GitHub-hosted runners only: on a self-hosted runner or a cloud VM the
command could reach the machine's metadata address and its credentials.

The gates and the guard probes' tests then get `/setup` read-only as their `HOME`, so none of
them can write there. If the command fails, cannot start or runs past 10 minutes, the run stops
with `checks-run` and names it, and the build agent never starts. Setup runs before the build
agent's first round, so an M or L run that came without a plan has paid for its plan stage by
then. Its time counts against the build stage's budget. A plan-only run does
not run it. A fix round after the pull request opens runs it again, before its agent. A branch that needs another version of a tool fails its gate, because
the folder comes from the starting commit.

`format` runs before `generate` and the gates of every round, in a container that gets what a
gate's gets, with no network, after the same package fetches and with a Postgres of its own when
the file lists one. All of it counts against the round's 22 minutes, of which the command itself
may take 5. What it wrote is what the gates check and the run commits. It may change only files
the run has already changed: if it creates, changes or deletes any other, one `generated` matches
included, the run stops with `formatter-outside-diff` and names the file. If it fails, on a syntax
error for example, or runs past its 5 minutes, what it wrote stays, the log says why
(`formatFailed`), and `generate` and the gates still run and report. Two failures end the round
there instead: a package fetch that times out before the command starts, which is not tried again,
and the round's own time running out during it. The build agent then gets the output under the
name `format command`, or a fetch's under its gate's name; no gate can be called `format command`,
so it is never mistaken for one named `format`. If docker cannot kill a command that ran out of
time, the run stops with `checks-run` and commits nothing, since the command may still be writing.
A formatter killed mid-write can leave a temporary file beside the source, as `gofmt -w` does;
that is a new file, so it stops the run with `formatter-outside-diff`. A file git ignores never
counts, even one the formatter's own edit to a changed `.gitignore` hides, because the commit would
not take it. The guard probes and a rebase repair do not run it. A fix round after the pull
request opens does, and one whose `generate` or gates fail is not committed or pushed.

`generate` runs before every round of gates, in a container that gets what a gate's gets and
nothing more, so it has no network either: a tool it needs comes from `setup` or the package
fetches. The packages the gates need are fetched before it runs, so it can use a tool one of
them installs. What it wrote is what the gates check and the run commits. A round with
`generate` starts Postgres and fetches packages twice, once for the command and once for the
gates, or three times with a `format` command too, all within the same 22 minutes. If it fails or
times out, no gate runs and the build agent gets its output as a failed gate named `generate`;
half-written files stay for the next round to rewrite. If it creates, changes or deletes a file its list does not match, even one the
agent had already edited, the run stops with `formatter-outside-diff` and names the file. A git
repository it leaves behind always counts, and a file git ignores never does, because the commit
would not take it. A plan need not name a file `generated` matches: the pull request lists such
files, matched by name only, and does not wait for them. One that is also protected or under
`.github/` still waits for the owner. The guard probes do not run it.

Every gate runs in a container with no network. The checks image is the one `go.mod`'s
toolchain pins, and the workflow that names it is not one a run's App may change. It carries
no bun, so the model job's bun, installed for its harnesses, is mounted into it.

Packages are fetched before the gates, in containers of the same image: Go modules when the
repository root has a `go.mod` or `go.work`, and bun packages for `web/` or for each
configured directory whose gate runs bun, from the frozen lockfile, without lifecycle scripts
and without the branch's `bunfig.toml`. A fetch container sees only the worktree, the cache it
fills and the bun binary, and gets no credentials, because the branch's own files steer what
it fetches. Its only way out is an egress proxy of its own to the public package hosts:
`registry.npmjs.org` for bun; `proxy.golang.org`, `sum.golang.org` and
`storage.googleapis.com`, where the Go proxy keeps large modules, for Go. A package from
anywhere else is not fetched, and the gate that needs it fails naming the fetch. This narrows
where a fetch can send data but does not close it: those hosts see every package name the
branch asks for, and the Go proxy contacts whatever host a module path names.

Once those gates pass, the pre-PR loop probes the guards the diff adds before it
reviews anything: it replaces each added guard's condition with `false` and runs the
tests that cover it in the same image, that package's for a Go guard and
`bun test --isolate` in `web/` for a TypeScript one (the TypeScript compiler in the branch's `node_modules`
finds those guards, inside the container), so a guard no test covers becomes a finding
the fix round has to answer. Every guard the diff adds is probed, one at a time with
each file restored before the next, while the build stage's budget lasts. A guard the
budget stopped the scan before, or whose probe could not run, is left unprobed and
reported in the PR's notes, never read as covered. After a fix round, only the guards
still open as findings, those left unprobed and any the round added are probed again.

A fix round that leaves the code not building — `vet`, the web build, or a format gate
the formatter's own pass could not fix — gets one repair round on that gate's output
before the guards are probed again and the diff re-reviewed, since the agent's sandbox
has no Go toolchain to see the error itself. A run takes at most one, and only while the
run cap, less the two minutes its commit steps keep, leaves six minutes for the round and
the checks after it; the round's own deadline is four minutes before the cap, so those
checks have room of their own. A test or lint failure gets none, and a gate still failing
after the repair is named in the PR's notes.

Go's `go.mod` sets **`go 1.27`** (anything from 1.22 has the stdlib `ServeMux` routing the
services use) and the **toolchain** that builds it; raise the toolchain deliberately.
