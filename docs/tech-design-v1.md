---
title: Forge Wingman — tech design v1
date: 2026-09-21
tags: [tech-design, forge-wingman, go, firestore, github-actions, cloud-run, command-code, omp]
status: draft
version: 1
---

# Forge Wingman — tech design v1

> **Input:** `prd-v1.md` (FR-1..25, NFR-1..8). This document settles *how*; the PRD
> owns *what*, and where they disagree the PRD wins and this file is wrong.
>
> **Supersedes nothing.** `business-requirements-v1.svg` and `operating-model-v1.svg`
> are deliberately technology-free; `architecture-v1.svg` is the only drawing here
> that names a runtime.

## General

**The shape, named: four deployables sharing one store** (the fourth, the webhook, since `adr/0013`). Not microservices —
there is no service mesh, no inter-service call, and nothing to orchestrate. Not a
monolith either. Each deployable has a different *trigger* and a different
*attendance model*, which is the only reason they are separate.

| Container | Forced by | Trigger | Attendance |
|---|---|---|---|
| **dispatcher** | FR-1 poll, FR-15 sizing, FR-22 selection, FR-23 notice | the webhook, or Cloud Scheduler as backstop (eight ticks an hour; a poll every 15 min, or 10 when the owner saved it) | unattended |
| **webhook** | `adr/0013` — enqueue in ~2 min (job start-up) | Linear `AgentSessionEvent`, public, signature-verified | unattended |
| **runner** | FR-2 worktree-per-run, FR-3/4 phases | dispatched per run | unattended |
| **surface** | FR-20 browse + statistics, FR-24 retry, FR-25 keyboard | HTTP, behind IAP | interactive |
| **store** | FR-6 record + completions, NFR-7 90-day bound | — | foundational |

The dispatcher and runner **cannot share an execution unit**: a ~30-minute run
in-process blocks the next poll and breaks FR-1's 15-minute promise.

### ~~Two containers~~ One container that deliberately does NOT exist

**Superseded (2026-09-24) by `adr/0013`:** the webhook receiver now exists, and the poll stays as its backstop. ~~No inbound webhook receiver.~~ FR-1's own note settles it — *"the 15-minute
tolerance is deliberate: it permits a polled implementation and therefore needs no
always-on inbound endpoint."* An endpoint would be a fourth deployable, a public
attack surface and a signature to verify, all to buy latency the requirement
explicitly declines.

**No message queue.** `engineering-defaults` records *Pub/Sub → Cloud Run jobs* for
async work, and it is the wrong primitive here — see `adr/0003`. FR-22 says the
dispatcher *"considers eligible tickets in **Linear priority order**, dispatches only
if the run's estimated cost would breach no ceiling, and otherwise records a
deferral … and reconsiders at the next poll."* That is a **query re-evaluated every
poll**, not a delivery. Pub/Sub has no priority ordering and Cloud Tasks cannot
re-rank, so either would be fought rather than used. The store is the queue:

```
admission  =  state == "queued"  ORDER BY linear_priority, queued_at
              → admit while FR-22 and FR-27 hold, up to N in flight
```

*Updated (2026-09-25):* this read `the next run = … LIMIT 1`. FR-27 made parallel
runs the default, so the query is walked rather than truncated; `adr/0003` records
the claim transaction and the `settings/ledger` document that makes reservations
exact.

*Updated (2026-12-22):* the data moves from two Firestore databases, `(default)` and `owner`, into one named `forge-wingman`, so every collection of the app sits in one place (`adr/0026`, which supersedes `adr/0019`). The collections are then reshaped to one kind of record each: the dispatcher's one-off documents in `dispatch` (`ledger`, `breaker`, `poll`, `peak-mode`, `auto-merge`, `open-rewrites`, `phase-wake`) become `settings` documents, and the notice, webhook, session, rejected, unfound and ruleset records told apart by an id prefix become `notices`, `webhook_sessions`, `session_bindings`, `rejected_tickets`, `unfound_prs` and `ruleset_marks`. Every read and write uses the new paths, and `runner firestore-reshape-cleanup` deletes the old `dispatch` documents once each has its counterpart. Rules: `base/CLAUDE.md`, `stacks/databases.md`.

*Updated (2026-10-13), forge-wingman #116:* the order gains a tie-break, `queued_at`
(oldest first; stamped at enqueue and requeue, kept when a run is answered or
released), and the webhook refreshes a queued or planned run's stored priority
(`adr/0013`). `adr/0003` records the third index and the `backfill-queued-at` step.

**Where the DLQ went.** `engineering-defaults` requires a DLQ and bounded retry on
every async consumer. With no queue there is no dead-letter topic, and the
requirements already carry both halves: FR-13 bounds retry at one escalation, and a
run that exhausts it terminates with a record naming both attempts. The record *is*
the dead-letter store, and it is queryable, which a DLQ is not.

### Language

**Go for all three, decided per component and not by default.** The full
comparison against Rust is in `adr/0009`, and three things about it matter more
than the verdict.

**It is not a performance decision.** Every component is I/O-bound glue against
Google APIs — one poll is ~280ms wall clock against ~2ms CPU busy, and Cloud Run
bills wall clock rather than cycles.

⚠️ **And it is not an ecosystem decision either — Rust is admissible here.**
`firestore-rs` is a well-maintained community crate at ~289k recent downloads
shipping ADC, transactions and aggregation; `google-cloud-storage` is first-party
Rust. An earlier draft rejected Rust on ecosystem and was wrong; `adr/0009`
records the measurement so the objection is not re-raised.

**What decides it is fit and cost:** a poller, a REST surface and a subprocess
runner sit in Go's column on every mainstream comparison; the canonical Go→Rust
migration case needs a hot path, a cache and a measured GC pause, none of which
exist here; the compile loop lands on the tuning phase; and Rust would be a fourth
ecosystem maintained solo. `engineering-defaults` reaches the same place by the
seam test: *"a standalone service, webhook receiver, media/PDF processor,
scheduled job or proxy has no seam to lose, so Go is its plain merit."*

⚠️ **Toolchain tracks LATEST STABLE; dependencies are PINNED.** Two different
rules because the guarantees differ: Go's compatibility promise makes a compiler
upgrade low-risk and it carries security fixes, while a transitive dependency
carries neither — and this runner is UNATTENDED, where §3a sends anything that
fails silently at 06:02 to boring-and-stable. **"Latest" is also not writable**, so
what goes in `go.mod` is a FLOOR plus the toolchain that builds it:

```
go 1.27              // language floor - the toolchain's minor, the only one CI builds
toolchain go1.27.1   // what builds it; raise deliberately
```

**The floor matches the toolchain's minor, because a floor is only true if
something builds at it.** CI reads `go-version-file: go.mod` and so compiles with
the toolchain alone; a lower floor would promise versions nothing ever tests.
This is an application shipped in its own image, not a library, so no importer
needs an older floor. *Updated (2026-09-24):* the floor was `1.22`, justified by
`net/http`'s `ServeMux` gaining method and wildcard routing there, which is the
whole argument for using the stdlib instead of a third-party router. That reason
still sets a hard minimum (on 1.21 the routing does not exist) but it never argued
against a higher floor, and `1.22` was never built by anything. Raise the floor
with the toolchain, in the same change.
Pinned does not mean stale — Dependabot or Renovate raises dependencies
deliberately, with CI proving each one. *(Recorded 2026-09-22: the owner's machine
was on go1.21.3, six releases behind and below the floor, and nothing in the design
stated a version where a build could enforce it.)*

⚠️ **`exhaustive` and `errcheck` are REQUIRED CI gates**, standing in for a type
system on FR-7 through FR-12's gate classes. That is the honest cost, and the
mitigation the decision depends on.

**TypeScript for the surface's client only**, as its own project (`web/`) — a
per-*project* split rather than a per-*layer* one — ordinary practice, and the
boundary is an HTTP contract of three endpoints rather than a shared type system.

## Frontend

**A Vite SPA — React + TanStack Router + TanStack Form — built to static assets and
served by the Go surface binary via `embed.FS`.** Not Next.js; `adr/0006` records
why.

**React is required, and by a requirement rather than a preference.** FR-24 retains
an unsubmitted note per row, restores it when the sheet reopens, keeps it
session-scoped and deliberately loses it on reload; FR-25 wants a roving-tabindex
listbox where Escape returns focus to the originating row *and keeps that note*.
That is the browser holding state between saves, which is `/tech-design` §3d's test
for a client runtime.

**It also fails the GoTH route on its own terms.** The Go stack pack records that
htmx does not handle keyboard shortcuts — so FR-25's entire focus model would be
hand-written JS, and htmx would be replacing a `fetch` call with an attribute while
the hard part stayed manual.

- **TanStack Form**, not React 19 form actions: `engineering-defaults` states that
  *"a client-only SPA loses PE entirely and should default to TanStack Form
  instead"*, and progressive enhancement is worth nothing on an IAP-fronted
  single-operator tool.
- **TanStack Router** for the three routes — inbox, run detail, statistics.
- **Tailwind v4 via `@tailwindcss/vite`**, installed with Bun beside the SPA — the
  standalone CLI is Tailwind's pick only where no `package.json` exists, and `web/`
  has one. Node is a build-time dependency only. *(Corrected 2026-09-23; see `adr/0006`.)*
- **Tokens** are generated, not transcribed. `design/tokens.py` is the single
  source; `theme.css` is the Tailwind `@theme` projection the build imports
  (generated in the vault's `design/`, copied to the repo's `web/src/`); `design-tokens-v1.md` explains the mapping and deliberately restates no
  values. `adr/0001` is the reasoning behind all three.

**Accessibility is a requirement here, not a practice.** NFR-8 sets WCAG 2.2 AA and
FR-25 names the WAI-ARIA APG listbox pattern explicitly: one tab stop, arrow keys
moving focus within the list, Enter opening the sheet and moving focus into it,
Escape returning focus to the row that opened it.

## Backend

### Dispatcher — Cloud Run job, woken by the webhook or Cloud Scheduler

One Go binary entrypoint (`cmd/dispatcher`). Per poll:

1. **Identity first.** FR-12 verifies the active git and `gh` identity match the
   configured personal account and refuses to start otherwise.
2. **Read the webhook's new-ticket rows, then poll Linear as the backstop** (`adr/0013`) for issues in the Forge team **delegated to the Forge Wingman
   app** — an app cannot be an assignee in Linear, so delegation is the trigger and
   the human assignee is left intact. Requires an OAuth app installed with
   `actor=app` and the `app:assignable` scope; see FR-1.
3. **Size** each new ticket — FR-15. Deterministic signals first and free:
   `/ticket-cut` title prefixes, keyword matches on schema/API/auth/money, whether
   the ACs touch more than one module, whether tests cover the named area. The
   classifier decides only the remainder, and a manual Linear label always overrides.
4. **Enqueue or reject** — a ticket above L is rejected with the reason recorded.
5. **Admit** runs in Linear priority order, oldest-queued first among equals, while every FR-22 and FR-27 condition
   holds — budget reservations, size, the owner's runs-per-repo cap, the review WIP limit, platform
   caps, the circuit breaker — up to N in flight. A run that waits records the
   *binding* condition. *Updated (2026-12-28), `FRG-568`:* admission no longer
   withholds a build whose planned files overlap a run in flight, and a finished
   build is no longer drafted for it; the PR body names that run as information.
   A rebase conflict only in files the checks file lists as `generated` is
   settled by taking main's version and running the checks file's `generate`
   command, and a mixed conflict shows the agent only the others and runs
   `generate` after its round.
   *Updated (2027-01-01):* a ready pull request that comes to conflict with main
   after it opened is repaired as well. Ahead of the claims, the poll dispatches
   `run.yml` at `stage: repair` for it, admitted like any other claim but taking no
   review slot, and counts it in `pull_repairs/<repository>#<number>` in the
   transaction that reserves its slot, so a crash spends the repair instead of
   repeating it. It gives a pull request 2 repairs, leaves one holding a person's
   commit or a change under `.github/` to the owner with a notice, and never
   writes the run's own row. GitHub's own signed update of the branch is not a
   person's commit. Outside the files that conflicted, the repaired branch must
   read as a plain merge of main does; auto-merge is withdrawn before the push. A
   head a repair refused is not tried again.
6. **Requeue a run stopped on a transient fault** (FRG-132). A run's stop carries a
   class when its recorded detail — or, for a stop that means a job failed outside the
   code (setup, the worktree, the PR job, no readable summary), the failed job's own log
   tail, which the runner reads at record time — names one of a closed list of transient
   signatures — a Go module proxy or checksum read, a network timeout, a lost runner.
   An abandoned claim carries none: it is as likely cancelled by the owner as lost. The poll
   returns such a run to the queue for up to two more attempts, each
   recorded with its class, ahead of the claim walk so the retry can be claimed by the
   same poll. The requeue only returns the run to the queue: the claim that follows is
   admitted like any other, so the ceilings, the review WIP limit and the breaker hold
   it. A stop with no matching class is never requeued on its own, and a run that has
   used its attempts stays stopped with a notice. A requeue or an abandon puts the
   ticket back to the state it held before the claim — the dispatcher's own
   requeue in the poll, and an operator's `runner requeue` — so a ticket is In
   Progress only while a run holds it.
7. **Claim** each admitted run with a Firestore transaction over the run row and
   `settings/ledger`: claim only if still `queued` and the reservation still fits,
   so no two polls dispatch the same run or overbook a window. "No document
   returned" means another poll won. The claim then moves the run's ticket In
   Progress, under the state id its own team's workflow names — a ticket already
   started (In Review among them), finished or canceled is left where it is —
   writing back the manual order a state change rewrites and reading both back,
   and records the state the ticket held before the claim on the run row. A
   Linear write that fails is logged, with the reason, and never withholds the
   run's start.
8. **Dispatch** by `workflow_dispatch` against the target repository.
9. **Notify** per FR-23 — link-only, and only for the five recurring classes
   (FR-11, FR-12, FR-18, NFR-1, FR-26's infrastructure stop). The same classes trip
   FR-27's circuit breaker, so no further run is admitted until a manual reset —
   except FR-26's infrastructure stop, which counts toward the provider halt instead.
10. **Ask the owner, at the poll's end** (FR-33). A run whose plan raised a decision it
   may not take alone parks in the `waiting` state — holding no runner and no
   reservation — while the poll posts that decision into the run's Linear agent
   session as one selection activity: at most four options, the recommended first,
   each carrying its cost. A reply matching an option resumes the run with the answer
   on its record (its `decisions` list, kept outside `runner.Record` so `Finalize`
   cannot clobber it); a free-text reply matching none re-posts the same options and
   never guesses; and no reply within the configured window (default 24 hours) stops
   the run as waiting-on-owner with one notice. The ask is once-only because the row
   records when it was posted, so the question is neither dropped nor repeated, and
   the dispatcher is its one decider (`adr/0013`) — the poll both posts and matches.

11. ~~**Delegate the queue's next ticket itself** (FRG-125).~~
    > **Updated (2026-12-26):** one exception to the next line: a ticket the owner hands over covers its blockers, which the dispatcher delegates (step 13).

    > **Retired (2026-10-19):** the dispatcher never delegates a ticket; work starts only when the owner delegates one (`adr/0018`). The paragraph below describes what was built (FRG-125, FRG-164) and removed (FRG-181); the eligibility rule it used is in git at `bc77711` for the surface's START PHASE to restore from.
    The poll delegates the next eligible ticket to the app while today's claimed runs are
    below the daily bar it was configured with and the
    review WIP limit has room. Eligible means an open ticket in the earliest milestone that
    still has open tickets, ordered by Linear priority: a `[BE]`, `[FE]` or `[SLICE]` title,
    a `repo:` label on the runner's allowlist and a `size:` label, ~~no `.github/workflows/`
    path in its body~~, no `wingman:hold` label, and no run row that has ended (step 6
    requeues a transient stop itself; every other ended run needs an operator's
    `runner requeue`). A ticket with an open blocker is delegated, since the dispatcher
    holds it anyway. It runs last in the poll, and the agent session a delegation opens
    wakes the poll that admits it. *Updated (2026-12-01, FRG-391):* the workflow-path
    exclusion is gone, so a body naming `.github/workflows/` or a file under it changes
    nothing, and START delegates such a ticket like any other. *Updated (2026-12-06,
    FRG-392):* ~~a run may change workflow files: the runner's App holds Workflows: write, and~~
    a push GitHub ~~still~~ refuses is recorded as `workflow-push-refused` with GitHub's words.
    *Updated (2026-12-23):* the App no longer holds Workflows, because a branch's own workflow
    could report the required checks and merge itself, so a run that edits a workflow file
    stops at its push and the ticket is the owner's. *Updated (2026-12-28, FRG-573):* after the
    build round and each fix round, every change under `.github/workflows/` is put back to the
    run's base before the gates and the review; the PR body names each file put back and quotes
    the dropped lines (fenced and shortened), and a run with nothing else changed stops with
    `workflow-change` before any review. The commit checks once more that the branch differs from its
    base nowhere under `.github/workflows/`, and a push GitHub still refuses stays
    `workflow-push-refused`. *Updated (2027-01-01, FRG-583):* where the trusted checks file lists
    `held_workflows`, a build keeps its edit of a workflow that list does not hold, and the `pr` job
    checks the branch's commits against `main`'s list before one step asks the App for Workflows to
    push it. Without the list, and in every fix round and repair, nothing changes.
    *Updated (2026-12-23):* a run withdrawn because its ticket closed or was taken back is an
    ended run here, so START skips its ticket; delegating the ticket by hand returns the run on
    the next poll, with no `runner requeue`.

12. **Mark a merged ticket Done** (*Added (2026-12-26), FRG-545; updated
    (2026-12-28), FRG-577*). While a project's
    `clear_blockers` setting is on, stopped or not, the poll moves a ticket of that project to
    its team's completed state (the one named Done, else the first), keeping its place in the
    Linear list and reading both back. The ticket must be open and have been built by a run whose
    own pull request merged and was not reverted, with nothing left to check. It is marked Done
    whether or not another open ticket blocks on it, and whatever waited on it can be claimed by
    the next poll.

    **Something is left to check** when any merged, unreverted pull request whose title names
    the ticket has an unticked checkbox, or, in its Verification section, a ⏳ or ❌ (or its
    shortcode), a table cell opening with `[ ]`, or a last cell opening with "pending". HTML
    comments and code fences are not read. The checks row (`check` job, or `make check`) does not
    count when it is ⏳ only for open review findings; it does when it is ❌.

    **A runner's pull request lists only its check row**, so a merged one counts as nothing left
    to check unless the owner adds a ⏳ row to it, before or after the merge.

    **The ticket stays open** when a pull request naming it has no Verification table, or a
    comment or fence whose end cannot be told; when an open pull request in any listed repository
    names it; when it carries `wingman:hold`; when its run is queued, in flight or waiting for a
    decision; or when the setting is off or unreadable.

    **A revert keeps it open too**, whether GitHub's button made it or a person did: another merged
    pull request that says it reverts, backs out or rolls back the ticket, or a merged pull request
    naming it, by number, address or merge commit. The reading is wide on purpose, since a ticket
    wrongly kept open is one the owner closes by hand; each poll logs why. Work landed again after a
    revert is closed by the owner too.

    **A repository that could not be read holds only its own project's tickets**: those of a Linear
    project it is listed under. Its open or closed pull requests failed to list, or the closed
    listing held one twice. That listing stops at a repository's 1,000 most recently updated, and a
    listing cut there still counts for a ticket created after the oldest one in it last changed.

    **A ticket seen closed once is never moved again**, whoever closed it, so one the owner reopens
    stays open. Each poll writes `ticket_done_at` on the ended run rows of the tickets Linear holds
    completed or canceled, among the rows updated in the last 30 days that it already reads for the inbox. So
    a merged ticket whose run last changed before that is left open too: it may have been closed once
    unseen. A ticket closed and reopened between two polls is not seen.

    **A move is recorded before it is made.** The run row takes `ticket_done_begun_at` and the
    ticket's Linear `updatedAt` (`ticket_done_from`) first, and `ticket_done_at` once Linear confirms
    the move; a requeue keeps all three. A move Linear refused drops the first two, so the next
    poll tries again. One whose outcome is lost (a timeout, a broken connection, a poll cut short)
    keeps them: a later poll tries again while the ticket's `updatedAt` is the one recorded, since
    the move then never landed, and otherwise leaves the ticket alone and logs
    `mergedTicketMoveUnsettled` on every poll.

13. **Start the blockers of a ticket the owner handed over** (*Added (2026-12-26), FRG-546*).
    Handing over a ticket, in Linear or by START, covers its blockers, and nothing else starts by
    itself (`adr/0018`). While a project is not stopped and its `clear_blockers` setting is on,
    each poll delegates the open blockers of every open ticket handed over whose run waits for a
    claim, and the blockers of those, in any phase of the same Linear project or in none. The next
    poll queues them as it does any delegated ticket, so the limits and the claim order are the
    same, and a blocked run still waits for its blocker.

    **A blocker is started only if it passes the test START applies to a phase's ticket**, has no
    run row, and its repository was reachable this poll. One that fails is left alone and its own
    blockers are still followed. One in another Linear project is neither started nor followed.

    **`wingman:hold` pauses the chain at the ticket that carries it.** A held ticket passes nothing
    on, whether it is the waiting ticket or one part way along. Blockers already started keep going,
    one that another waiting ticket needs still starts, and taking the label off resumes the chain
    at the next poll.

    **`blocker_starts/<ticket>` says who handed a ticket over**, and one rule reads it: the poll
    never starts the owner's ticket, and only the owner's ticket has its blockers started. It is the
    owner's (`owner_at`) in three cases: START recorded it before delegating it, a poll found it
    delegated with no record, or a poll whose Linear read began after the hand-over found a blocker
    it had started with its delegate gone. The
    poll records its own hand-over before making it, so taking back the first ticket ends the chain,
    and a blocker the owner takes back is not started again. The first time a chain reaches such a
    ticket, the poll logs `blockerNotStarted` with `reason=handed-over-before`; hand it over, or
    press START again, to have it built.

    **An unfinished START leaves alone what the owner took back.** Each ticket START delegates is
    recorded as confirmed (`confirmed_at`), whatever `clear_blockers` says. The poll that carries on
    a pending request skips a ticket confirmed since the request was made; when nothing else is
    left, the request is carried out. A new START covers the ticket again. While the records cannot
    be read, START delegates nothing and its request stays pending.

    **What a poll cannot see.** Nothing is started where the cases below look the same, unless the line says so:
    - A ticket handed over by hand and taken back between two polls, or while the setting is off,
      leaves no trace, so it can still be started as a blocker.
    - A blocker the poll began to hand over and the owner then delegated by hand, or one taken back
      and handed over again unseen, still reads as the poll's: its blockers do not start for it.
      Taking it back for one poll, then handing it over, makes it the owner's.
    - A ticket START recorded and Linear then refused stays the owner's. The pending START tries it
      again, but once that request is refused or replaced, nothing starts the ticket until the owner
      hands it over or presses START again.
    - A ticket START delegated without learning so, or without recording it, and taken back before the
      next poll is delegated again if that START is still pending.
    - An owner's ticket whose record could not be written, and that is taken back before the next
      poll, reads as handed over by nobody. Tickets that block another are recorded first.

    **A hand-over Linear refused is tried again by the next poll.** One whose outcome is unknown, a
    server error (5xx) included, is tried again only while the ticket's `updatedAt` is unchanged;
    once it changes, the ticket counts as taken back. A hand-over begun less than a minute ago is
    left to the poll that began it.

    **Two repositories on one Linear project** both need the setting on. A stop holds only the
    stopped repository's tickets, as waiting tickets and as blockers.

    The snapshot's `also_starts` lists the blockers that start this way once START has delegated the
    eligible tickets, less those tickets: blockers in another phase or none, and those of the current
    phase in another repository on the same Linear project. START leaves them to the next poll.

    Each poll reads one record for every open ticket that is delegated or blocks another open one.

14. **Say why each blocked ticket waits** (*Added (2026-12-26), FRG-547*). The snapshot's `waiting`
    lists every open ticket of the current phase with an open blocker, in number order, with one
    blocker and a reason: the first by number that needs the owner, else the first. The settings
    change none of the reads.

    | Reason | The blocker | Needs the owner |
    |---|---|---|
    | `decision` | its run waits for an answer | yes |
    | `queued` | its run waits to start or will be requeued, or it was handed over and not yet admitted | no |
    | `held` | `wingman:hold` keeps it, or its queued run, from starting | yes |
    | `running` | its run is planning or building | no |
    | `merging` | the inbox leaves its pull request out, since it merges by itself | no |
    | `draft`, `merge` | its pull request is open, from its run or named in the title | yes |
    | `merged` | its pull request merged and the ticket is still open (below) | yes |
    | `stopped` | its run ended and the inbox lists it for a retry | yes |
    | `in-progress` | started, with no run | no |
    | `other-project` | not started, in another Linear project | yes |
    | `by-hand` | no run can build it, it is in triage, its run ended with nothing to retry, or neither the rule nor START will hand it over (below) | yes |
    | `not-started` | it starts by itself or with START | only while `clear_blockers` is off |
    | `unknown` | its pull requests, its state, or who handed it over could not be read | no |

    A live run decides first, then its pull request, then how the run ended, then the ticket's own
    state; the hold label wins over `queued`, and `other-project` over the label. A run that was
    withdrawn, or whose ticket was seen closed after it was last queued, counts as no run once its
    pull requests are ruled out: a reopened ticket reads by its own state.

    **`stopped` promises a retry**, so the inbox's own test decides it. A run that was cancelled or
    abandoned, made no changes, had its pull request closed unmerged, or last changed before the
    inbox's 30 days reads `by-hand`. So does a blocker marked Duplicate, until the blocked-by link is
    removed.

    **A merged pull request that only names the ticket in its title** counts as the ticket's own once
    the ticket was begun. One not started and with no run reads by its own state, since the poll may
    start it. A ticket begun by hand whose first of several pull requests merged therefore reads
    `merged`, though work is left: leave the ticket's id out of the title of any part but the last. A
    ticket finished by hand but left not started is built again once handed over, so mark it Done.

    **Nothing will hand a blocker over**, with the setting on, when it is the owner's and
    START would not take it (the poll logs `handed-over-before`), when the hold label on the waiting
    ticket pauses its chain and no other ticket brings it, or when it was left out of a phase whose
    runs are still queued or in flight, since START is offered only once they end. While none is, a
    ticket the snapshot lists as `eligible` reads `not-started`, whoever handed it over before, unless
    an open pull request names it. Where two repositories share the Linear project, the START that
    takes it can be the other repository's.

    `merge` and `merging` are told apart by the function the inbox uses, so the two agree. That reads
    GitHub and the auto-merge settings once each a poll, and only while a blocker's pull request is
    marked for auto-merge. When GitHub does not answer within 15 seconds the row reads `unknown`.

    **Only the direct blocker is shown.** A `queued` blocker can itself wait on a ticket that needs
    the owner, which shows only on that blocker's own row, and only if it is in the current phase. Two
    tickets that block each other each read as waiting on the other for ever; nothing marks the cycle.

**Why a Job and not a service:** nothing calls it over HTTP. It is started by the schedule or by the webhook's run request (`adr/0013`), and the public endpoint lives in the webhook service, not here.

### Webhook — Cloud Run service, public, signature-verified

One Go binary entrypoint (`cmd/webhook`), built in Phase 3. It verifies Linear's
`Linear-Signature`, writes a new-ticket row keyed on the issue id, starts a dispatcher
execution and returns inside Linear's 5-second limit. It decides nothing — `adr/0013`.

### Runner — a Go binary invoked by a GitHub Actions reusable workflow

**Per target repository, never centrally.** `adr/0002` records the three
independent reasons — log exposure, billing, and GitHub's own acceptable-use
language. A reusable workflow living in each target repo, called with the run id.

| Step | Requirement |
|---|---|
| fresh VM, fresh checkout | FR-2 isolation, free — nothing to build |
| create the worktree and branch | FR-2 |
| fetch the projection for the current rule-stack sha from Cloud Storage; refuse if absent | FR-19 — full for plan, trimmed for build; `adr/0012` |
| the harness's read-only profile for the plan phase, edit and shell refused (omp: `--approval-mode always-ask`) | FR-3 |
| the harness's build profile for the build phase (omp: `--approval-mode yolo`) | FR-4 — an edit outside the plan's list is listed in the PR body and holds nothing; a file the checks file's `generated` list matches is listed apart from it. *Updated (2026-12-29), `FRG-574`:* an edit outside the plan's list no longer drafts the PR or holds auto-merge |
| the repo's checks, fed back to the builder for up to 3 rounds; then one review by a different model against the ACs | FR-28 — same tier throughout, so never FR-13 escalation |
| open the PR, state decided at creation | FR-5 — never transitioned afterwards; still-failing checks make it a draft. *Updated (2026-12-01):* open findings no longer do — a review that ended without error, with no gate failing after a fix round and no stop, opens the PR ready with each finding and how the run left it listed (FRG-386). *Updated (2026-12-03), `FRG-403`:* neither do failing checks — every gate is re-run after each fix round, and a gate still failing when the fix rounds end, on the round limit or the review time, opens the PR ready and marked `needs_owner` |
| write the run record and upload completions | FR-6, and NFR-7's stdout prohibition |

~~*Updated (2026-10-05):* the two phase rows named `opencode run`; the harness is
Command Code since the record then numbered `adr/0015`.~~

*Updated (2026-10-07):* the two phase rows named Command Code's `--plan` and `--yolo`.
The harness is now configuration per plan: omp by default, opencode as fallback
(`adr/0015`, FRG-57, FRG-63, FRG-65).

**Gates are enforced in three places, deliberately.** The harness's restricted
profile denies the tool (*Updated (2026-10-07):* each adapter's read-only profile,
which the conformance suite checks refuses edit, write and shell — omp's
`--approval-mode always-ask` by default, `adr/0015`; this said Command Code's
`--plan`, and before that opencode's per-agent `permission` block); the runner refuses and records; and the
capability is **withheld** rather than merely denied — the job the model runs in
never holds permission to mark a PR ready or to merge, so FR-5's "the runner
cannot change it" is structural rather than conventional.

*Updated (2026-09-25):* this said the `GITHUB_TOKEN` is *scoped* to withhold it.
Scope alone cannot: creating a PR and marking it ready are the same
`pull-requests: write`, the only PR scope GitHub offers. The withholding is a
**job boundary** — the model's job holds a read-only token, and a separate job
running fixed steps opens the PR. Each job is a fresh VM, so the split is real.

*Added (2026-11-05), `adr/0023`:* the same boundary keeps a running build off its own run
row, so progress travels the other way: the runner in the model job creates
progress objects (*Updated (2026-11-05):* named by run row, attempt and stage, `adr/0023`) in the completions bucket (create-only, the grant
it already holds), and the surface reads only that prefix, as untrusted display data.

**Every target repository must allow Actions to create pull requests.** GitHub's
*Allow GitHub Actions to create and approve pull requests* setting decides whether
`GITHUB_TOKEN` *"can create and approve pull requests"*, and it starts off, so a
repository onboarded without it runs the whole build and then fails at the PR.
Since the runner is per repository (`adr/0002`), this is a per-target onboarding
step, not a one-off. It also permits approving, which grants nothing while no
branch rule counts approvals. *(Found 2026-09-25 while grounding FRG-13:
forge-wingman read `can_approve_pull_request_reviews: false`.)*

**Actions artifacts inherit the repository's read access**, so on a public target
they are public. Anything private to a run — the projection, the completions —
moves between the runner and Cloud Storage directly and never through an
artifact; only the diff, which becomes a public PR anyway, may cross jobs as one.

**The 14 GB runner disk is the real ceiling.** Shallow clones (`--depth`) and
`actions/cache` for the dependency tree. Exhaustion is an **infrastructure fault
per FR-13** — the run terminates and never escalates a model tier, because no
model can fix a full disk.

### PR review — a workflow from main, and what it does when the reviewer is out

`pr-review.yml` runs as `pull_request_target` from main's copy and never runs the PR's
code. Three jobs each hold one credential: `context` a read token, `review` the model
key alone, `post` the comment and status writes plus the App token for the merge
request. It posts one marked comment and the `wingman-review` status, and requests
auto-merge for an eligible PR at the reviewed head once the owner's switch and that
repository's choice are on with no escaped PR, pinned to that head (`FR-16`), unless
the review graded a finding high,
which adds `wingman:needs-owner` and holds the merge; med and low findings merge. A
review whose diff left out generated files holds the merge without adding that label
(`FRG-543`). Main's own checks file and rules can hold it too (below). Branch protection
requires the `go` and `web` checks and no approval.

*Updated (2026-12-01), `FRG-387`: the review reports and no longer holds.* The request is
decided by `pr-review-post` from the pull request's own state — the switch, the latch and
eligibility at the reviewed head (`open`, not a draft, a run's branch, labelled, head
unchanged since the review read it), and from main's gate below. It reads no check's
result: the review often posts before the checks finish, and branch protection holds the
requested merge until they pass, so reading one would only leave the PR waiting for the
owner. A clean review, general or
specialist findings, a `ticket:` finding, a high risk, a specialist that did not review,
an exhausted allowance and a review whose verdict could not be read all request it. The
rewrite rate is read at `pr-meta` for the PR body's line and nowhere else. Every refusal
names its gate in the comment and logs `prReviewMergeDeclined` with its reason, and every
comment and no-verdict status states the decision, so a PR set to merge never says it
waits.

*Updated (2026-12-03), `FRG-404`: a high finding holds again.* A review of the reviewed head
that grades a finding high adds `wingman:needs-owner` and requests no merge, and a PR carrying
that label gets no merge from a review that graded nothing (timed out, or unreadable); a newer
head's review that grades none high takes the label off an eligible PR. Med and low findings,
a `ticket:` finding and the other cases above still request it.

*Added (2026-12-25), `FRG-529`: main's gate.* For an eligible run's PR at the reviewed head,
`pr-review-post` reads main through GitHub once per post, in a 30-second window of its own,
never from the job's checkout or the PR's copy. It holds the merge, and withdraws one
already requested, when any of these is true:

- Main's rules do not require every check `merge_checks` names in main's
  `.wingman/checks.json`, or `go` and `web` when there is no file or it names none.
- The PR changes a path that file protects, on either side of a rename, or the file itself.
  It also gets `wingman:needs-owner`, which later reviews of the same change leave on.
- The PR changes a migration under the file's `migrations` folder that waits for the owner:
  one whose deploy section removes or rewrites existing data, one already on the default
  branch, or one that could not be read or judged. It also gets `wingman:needs-owner`.
- The PR targets another branch when the review ends, which main's rules do not govern.
- The file, the rules or the full list of changed files cannot be read, or the file is
  invalid. The label is then never taken off. Only a listing of main's files without the
  checks file counts as no file; a 404 does not.

A hold made earlier keeps its reason, and the comment names the gate's causes after it.

**Auto-merge — *Updated (2026-10-19)*, `adr/0018`.** Whether an eligible PR may merge at
all is ~~one metric-gated rule and~~ the owner's switch: the switch is stored at
`settings/auto-merge`, set with `runner auto-merge` and by the surface's own handler, and
~~auto-merge is on when the trailing rewrite rate is 10% or less over the ten newest measured
merged PRs and none of them is an auto-merged PR a later merged revert names. pr-meta marks
a PR eligible only when the rule is on and the switch is on.~~ **Updated (2026-10-31):**
auto-merge is on when the switch is on; the trailing rewrite rate over the ~~ten newest~~ thirty
newest measured merged PRs, and any auto-merged PR a merged revert names, are shown against a
10% guide and gate nothing. pr-meta marks a PR eligible when the switch is on. It replaces the
`WINGMAN_AUTO_MERGE` repository variable, which the dispatcher could not read.
**Updated (2026-11-10):** the rate gates again, under the switch. pr-meta marks a PR
eligible only while the switch is on and the ~~trailing-10~~ trailing-30 rate over the merged PRs a
**human** merged (a PR that merged itself is left out, and so is a row measured before
GitHub's `merged_by` login was kept) is at or under the bar; exactly at the bar allows it.
The bar is stored beside the switch, defaults to 20%, and is set with `runner auto-merge -bar
<percent>`; a rate that cannot be computed, a bar that is not a number from 1 to 100 and a
settings read that fails all hold auto-merge off, each named in the run's wait reason and
the PR body. An auto-merged PR a later merge reverted or named as fixed (`fixes #<n>`)
within 7 days latches auto-merge off until the owner switches it on again. A size-S run is
eligible without a recorded plan; a size-M or L run without one still waits.
**Updated (2026-11-13):** the rate is a guideline again and gates nothing. pr-meta marks a PR
eligible while the switch is on and readable and no escaped PR holds it, whatever the rate —
above the guideline, unread, or unmeasurable. The ~~trailing-10~~ trailing-30 rate over the merged PRs,
every runner merge counted, is shown against a fixed 20% guideline on the Autonomy
page, in the inbox's wait reasons and in the PR body; it is read for those words and holds
nothing. The stored bar and `runner auto-merge -bar` are gone, and a bar value still in the
document is left unread. An auto-merged PR a later merge reverted or named as fixed
(`fixes #<n>`) within 7 days still latches auto-merge off until the owner switches it on
again. A size-S run is eligible without a recorded plan; a size-M or L run without one still
waits.
**Updated (2026-12-01):** the ~~trailing-10~~ trailing-30 rate reads every merged runner PR, whoever merged
it: a PR that merged itself counts with its owner lines (usually 0), and so does a row
measured before the `merged_by` login was kept. No merge decision reads the rate (`FRG-387`
removed it from the exhausted review), so the window no longer needs to leave them out; the
struck-through reasoning in `adr/0018` about a 0% PR nobody read stays as the record.
**Updated (2026-11-19):** a red main whose first red commit is an auto-merge is a latch
trigger, with a prepared revert. When main fails a required check, the dispatcher follows
main's first parents back, at most 20 commits, to the commit that turned it red: the oldest
failing commit whose own first parent passes. When that commit is the merge of a run PR the
product merged itself, the dispatcher opens a `Revert "<title>"` PR of it through GitHub's
`revertPullRequest` mutation, leaves it for the owner (never marked eligible), latches
auto-merge off naming the auto-merged PR, and records `reverted_by` on its run row; a revert
already open is taken instead of another, and a merge is reverted once. A first red commit
that is not a product auto-merge opens and latches nothing, and checks still pending on the
way leave it for the next poll. The dispatcher's GitHub token needs Contents and Pull
requests write for the revert.

**Updated (2026-12-08):** the rate is pooled over the last 30 merged runner PRs, so a read
short of 30 shows no rate on the trailing tile, the status line, the per-PR column or the
chart, and every merged PR counts in the window. A point on the Autonomy trend opens its own
card on hover, tap or the arrow keys.

**Updated (2026-12-23):** auto-merge's owner switch is global and each repository has its
own choice in the same `settings/auto-merge` document, defaulting off until saved.
`runner auto-merge -repo <owner/name> -mode on|off` changes only that repository's choice,
leaving the switch, other choices and the escape latch untouched; `runner auto-merge` alone
prints the switch and every saved choice, and saving a choice when no document exists creates
it with the switch on. The switch still turns every repository off at once, and switching it
on turns on no repository whose choice is off. A PR in a repository whose choice is off or
unsaved is not marked eligible and reports `repository-off`; a settings read failure or a
saved choice that is not true or false reports the unread reason, as do two saved spellings
of one repository. The escape latch stays
global, while another repository's escaped PR is named only as another repository's pull
request without its repository or PR number; one of the same repository is named as before.
The inbox reads the choice live and lists a PR whose repository choice is off with
`auto-merge-off`. It leaves an eligible PR out only while its review runs, or while GitHub
shows its merge requested with no conflict and no failed `go` or `web` check. ~~The Autonomy
page reads `repository-off` while no repository is on.~~ *Updated (2026-12-24):* the Autonomy
page says auto-merge is not switched on for any project while no repository is on, and a
project chosen in its filter shows that project's own state and reason; `GET /api/autonomy`
serves one for each saved choice in `auto_merge_projects`, and a project it leaves out is off. A review that finds the settings
holding auto-merge withdraws a request already made on an eligible PR.
After the merge the owner enables this repository with the new command; until then its pull
requests wait.

**Front-end hold — *Updated (2026-10-13)*, forge-wingman #115; per project
*Updated (2026-12-28)*, FRG-567.** Eligibility for auto-merge (`FR-5`) holds a PR that
touches the front end for the owner while its project's **Front-end changes** choice is
off, or cannot be read. It stays ready, not a draft, and any size is held; size takes no
part in the decision at all (FRG-386). The choice lives in `settings/auto-merge` beside
each project's auto-merge choice, is saved from the project's settings window, and is
on or off per project: on, a front-end change is eligible for auto-merge like any other;
off, it waits for the owner. A project with no saved choice reads off, so a newly listed
one starts off, and listing one again forgets the choice saved while it was listed
before. The projects listed before 2026-12-29 (UTC), when this shipped, get a stored
choice from the surface, once, at the start of its first new revision: off for the
repository `WINGMAN_FRONT_END_PATHS` named then, on for the others, and a choice already
saved kept. If that write fails, the next start tries again, and a project listed since
that date is left unsaved, so off.
The surface does it because each repository's runs read their own copy of that variable,
so no run knows what the others declare. A change is front-end when the ticket
carries the `area:fe` Linear label (carried on the ticket and the run record, set only by
the dispatcher), a changed file falls under a prefix declared for its repository in
`WINGMAN_FRONT_END_PATHS` (a JSON object of repository to prefixes), or a changed file
ends in `.css`, `.html`, `.jsx`, `.scss`, `.svelte`, `.templ`, `.tsx` or `.vue`. The
two failure directions differ on purpose: unset holds nothing on paths, while an
unparseable value makes every PR a front-end change. A rename reports both its old and new
path. The PR body names why it waits and tells the reviewer to run `/fe-sweep` before `/pr-review`.
`pr-review-post` rechecks the project's choice before requesting a merge and withdraws a
request already made when the choice is off; a hidden marker in the PR body keeps a
front-end change identifiable when the choice was on as the PR opened, and the files at the
reviewed head, judged by the same declared prefixes and suffixes, catch one a fix round
added. Known limit: switching the choice off does not by itself withdraw a merge already
requested. The next review of the PR does; until then the PR can still merge once its checks
pass. The Auto-merge switch has the same limit.

**When the reviewer is unavailable — decided 2026-10-12 by the owner; built
2026-11-16.** A review whose models all fail returns **no verdict**, which named no
cause and requested nothing (seen on two PRs on 2026-10-11 and 2026-10-12, when the
GOAT allowance was spent). The decision splits the two causes a no-verdict hides:

| Review ended | Today | Decided |
|---|---|---|
| clean | auto-merge requested | unchanged |
| findings | waits for the owner | requests auto-merge on the same gates as a clean review (FRG-387). *Updated (2026-12-01):* open findings alone no longer make the PR a draft either: it opens ready with each finding listed (FRG-386) |
| no verdict — **allowance exhausted** | waits for the owner | requests auto-merge if the PR is eligible at the reviewed head and the owner's switch and its repository's choice are on with no escaped PR, and main's gate holds nothing (FRG-529); branch protection holds it until the checks main requires pass |
| no verdict — **failed or timed out** | waits for the owner | requests auto-merge on the same gates as an exhausted allowance (FRG-387) |

*Updated (2026-12-25), `FRG-543`:* a review whose diff left out generated files
holds the merge for the owner, without adding `wingman:needs-owner`, and names
the omitted files and count in its comment. Every row above requests no
auto-merge when the reviewed diff had generated files left out; a review that
would otherwise be clean, carry findings or have no verdict instead logs
`generated-left-out` and waits for the owner. The count comes from the job that
filtered the diff, so a review job that ends without a verdict holds the merge
too, and such a review never takes `wingman:needs-owner` off.

An allowance runs out on a schedule and refills, so it is not a fault of the
reviewer, and holding every eligible PR behind it stalls the unattended loop for
hours. **What it accepts:** a PR with zero open boxes merges having had no
review beyond its own checks and the build's pre-PR review (`FR-28`), so a defect
those cannot see ships. The comment states it plainly (*merged without review:
reviewer allowance exhausted*), and the eligibility rules and the `FR-17` sample bound
how often it applies. *Updated (2026-12-01):* the sample no longer holds a PR from
merging, and it no longer withholds post-open fix rounds either; it stays a recorded
mark on the run row for the owner's own reading (FRG-386). *(Judgment call, the owner's; no authority prescribes it.
Revisit when review models fall through the ordered plan list, `FR-14`, which would
make the case rarer.)*

**An allowance here means any reviewer's, and each has its own marker.** The product's
own review runs its models on a coding plan, whose exhaustion the plan's allowance
markers name (`FR-26`). GitHub Copilot's review is auto-requested on every PR and draws
a per-user quota; when that is spent its review reads *unable to review this pull
request because the user who requested the review has reached their quota limit*
(seen on three PRs, 2026-10-11 and 2026-10-12). Copilot gates nothing (the branch rule
requires no approvals), so its quota being out holds no PR and needs no handling beyond
being recognised as that state, not as a finding. The builder's own plan allowance is a
different matter: admission already defers or falls through it (`FR-22`, `FR-26`) and
it never reaches the merge.

**The classifier the review needed — built 2026-11-16.** "No verdict" is not evidence of
an exhausted allowance: the two failures above read *agent failed* and *timed out*, which
fits a spent allowance without proving one. The cause comes from the reviewer's own
marker, carried through the verdict step as a closed state, never inferred from the
absence of a verdict: each attempt the review records is classified from the plan's
allowance markers (`FR-26`), and an attempt whose model reported its allowance spent is
kept as **allowance exhausted** rather than *agent failed*. The comment and the
`wingman-review` status then name the cause — *no verdict: allowance exhausted* when
every model reported it, *no verdict: failed* otherwise — so a spent allowance reads
different from a broken reviewer, and `fix-await` still stops the loop on either. The
merge request is the one decision `pr-review-post` makes for every review alike, and
*Updated (2026-12-01), `FRG-387`* it is no longer an exhausted allowance's own: the switch
on with no escaped PR, the PR eligible at the reviewed head and main's gate holding nothing
(`FRG-529`), with branch protection holding the merge until the checks main requires pass
there. The rewrite rate
gates nothing here; it is quoted on the PR body and on the Autonomy page against its
guideline. Every refusal names the gate that held it in the comment, and a review that
returns no verdict says in the comment and the status whether the PR is to be merged
without one. It is the `merge` output the post writes, so the request is pinned to the
reviewed head and a later push withdraws it by the same workflow.

**Risk level — built 2026-11-24.** After the general review, one
specialist reviews each area the diff touches (`internal/runner/review_areas.json`: its
globs, its lens and a `high_when_run` flag), and each one's findings, or why no model
reviewed it, are kept in the verdict. Every review comment carries one line, `Risk: low`
or `Risk: high (…)`, right under its heading and outside every code fence, naming what
raised it. The level is derived from the verdict and the loaded configuration whenever it
is read and is never stored, so no finding or verdict field can state it. It is **high**
when any specialist reported findings, or when a specialist the configuration marks
`high_when_run` ran at all, answered or not; otherwise **low**, and always low when no
specialist ran. A specialist the configuration does not name raises it too, since it
cannot be checked against the flag; the verdict reader already refuses such a name, so
that is a second line. *Updated (2026-12-01), `FRG-387`:* the risk, a specialist's
findings and a specialist no model reviewed hold nothing — none names a gate of its own —
and a clean review's status keeps `; risk high` and `; not reviewed: <names>`, the names
cut to fit GitHub's 140 characters first and then the model's name, so `fix-await` still
reads the `Clean:` prefix. A review whose specialist reported findings keeps the findings
status.

**The review record — built 2026-11-24.** Once the post step has written the comment,
the status and the `merge` output, it stores one document at `pr_reviews/<pr>-<head sha>`
with every model call the review made (role `general` or the specialist's area name,
model, outcome, tokens and dollars; only the call that answered has tokens), the call
count and their total, the risk level and the specialists the review asked for. The
total is the footer's. It holds no finding text, the same head posted again replaces the
document (so a re-run of a head overwrites the first run's spend), and a new head adds one. A write that fails is logged as
`prReviewRecordUnwritten` and changes nothing already posted or decided. The post
identity holds only `roles/datastore.viewer`, so the write is refused until that role is
`roles/datastore.user` (`infra/identity.tf`).

**The markers name their confirmation, and a review reads only the harness's own
report — built 2026-12-07 (`FRG-340`).** Each entry in `allowance_markers`
(`internal/providers/providers.json`) states its `confirmation`: the live message it
was confirmed from, with the provider and date, or `unconfirmed`. **All five are
unconfirmed:** no live exhaustion has been recorded yet, and the first one that does
becomes the recorded fixture (`FRG-416`); the stderr fixtures
committed with the classifier are synthetic. `internal/providers/config.go` refuses an
entry that leaves its confirmation out, names it blank, or states a message that does
not carry the phrase. Because a merge can rest on the classification, a failed
review's allowance is read only from its harness's own report: omp's structured
error event, written from the message's error field, which the model cannot produce
as text. Stderr is not read for an allowance, so a phrase inside quoted prompt or
diff text — including a raw `omp error:` echo at column zero — claims nothing, and a
free-text marker with no harness report reads *no verdict: failed*. A future harness
that reports a limit only by an exit status would answer that report from the status;
no registered harness does today. The build path is unchanged: a failed model there
still reads the configured phrases from its whole stderr and advances to the next
model, since no merge rests on it. One residual remains in the review: a provider's
own error message that itself quotes a marker still reads as exhausted, which is the
provider's report rather than text the runner can check. That keeps the safe
direction: an unrecognised allowance costs the owner a look at an eligible PR, while
a marker guessed too broadly would report a spent allowance for a review that merely
failed.

### Surface — Cloud Run service behind IAP

One Go binary entrypoint (`cmd/surface`) serving the embedded SPA plus three JSON
endpoints: list runs with filters, read one run, and act on one run. Reads
Firestore directly; writes to GitHub through the **owner's** credential, because
FR-20 requires each write action be performed *as me, not as the runner*.

*Updated (2026-12-20):* the surface may also **wake the dispatcher** (`roles/run.invoker` on the
job, as the runner holds), so Refresh re-checks a repository the dispatcher cannot read without
waiting for the next poll (`adr/0024`). It never checks reachability with its own token, which is
a different credential.

**Completions are never proxied through the service.** `engineering-defaults`:
*"never proxy bytes through the app — issue a signed URL and let the client talk to
the bucket directly."* The surface issues a short-lived signed URL for a
completion; the browser fetches it from Cloud Storage.

**Which gates apply to the surface is settled by FR-20 and not re-derived here:**
FR-8 and FR-11 bind whoever acts, so they apply. FR-7, FR-9 and FR-10 gate the
*agent* from reaching a person, guessing, and choosing — and the operator is the
person, doing the choosing they opened the surface to do.

**The Autonomy statistics are computed at read time from one capped query of measured rows, with repo, size and models written onto the row when it is measured; no rollup until the revisit triggers in `adr/0016` fire.**

*Updated (2026-10-28):* **the run success rate follows the same read path, and a run's CI result is written once onto its row: the dispatcher's 15-minute poll finds the agent's last commit by author and writes `pr_head_sha` and `checks_result` when the required checks settle, and writes `unresolved` with the head sha once a run's checks have stayed pending 24 hours (`adr/0022`, updated 2026-10-29 and 2026-11-18).**

### AI — TWO seams, and they are not the same shape

⚠️ **This section previously said opencode "is the whole AI layer". It is not.**
There are two model seams and they differ in shape, cost model, latency and
failure mode — which is why they get separate providers rather than one
abstraction spanning both. Unifying them because they are both *AI* would be
picking the wrong axis. See `adr/0010`.

#### ~~The BUILD seam — opencode~~ ~~The BUILD seam — Command Code~~ The BUILD seam — the harness

**Superseded (2026-10-07) by `adr/0015`, in its harness:** the plan and the harness
are separate configuration. The model prefix names the plan; the harness is a default
and an ordered fallback per plan, behind the `Harness` interface, and every adapter
passes one conformance suite (FRG-62, FRG-57). Today omp is the default (FRG-63) and
opencode the fallback (FRG-65); the Command Code CLI is retired, its adapter
removed after FRG-65. The plan is still GOAT, reached through Command
Code's Provider API.
*Updated (2026-10-12):* plans are now an ordered list in configuration — OpenCode Go
first once its session header and terms clear, GOAT second; a ticket keeps one plan for
its whole life and falls through at admission (PRD FR-14, FRG-54, `adr/0015`).

~~**Superseded (2026-10-05) by the record then numbered `adr/0015`:** the harness is the Command Code CLI and the
provider its GOAT plan ($10/month; $14/5h, $35/7d, $70/month). The seam's shape below
is unchanged.~~ *The GOAT plan and its windows stand.*

**opencode is the harness.** Per-agent `model`, `prompt` and `permission`;
provider OpenCode Go, with pay-per-token documented as the fallback. No
orchestration framework and no Python — `adr/0005`. This seam generates text,
runs long, costs real tokens, and is what FR-22's allowance windows ration.

#### The DECISION seam — FR-15's sizer

**It is not a harness call, and it never touches the build path.** The sizer
runs inside the DISPATCHER, before a run is enqueued at all — step 3 of the poll
above. The harness is the runner's; the two never meet. *Updated (2026-10-07):
this named opencode, `adr/0015`.*

**Its shape is a classification: unbounded in, bounded out.**
`engineering-defaults` names exactly this as the cheapest thing to buy, *"because
a closed output set is gradeable against decisions humans already made"* — and
FR-15 already specifies the grading set, a held-out set of hand-sized closed FRG
tickets.

**FR-15 needs a CALIBRATED probability, which is the whole reason this seam is
separate.** It demands two thresholds off one classifier because the decisions
differ in reversibility — S/M loose, M/L strict with *"any doubt routes to
review"*. A threshold is meaningless without calibration, and asking an
autoregressive model to emit a confidence number does not produce one: it says
0.9 and that figure means nothing in particular.

**The decision seam also runs off the allowance windows — but that is a minor
benefit, not the reason.** Quantified 2026-09-21: sizing ~200 tickets a month at
~2k tokens each consumes **0.2–2% of the $60 monthly allowance** and 0.1–1% of a
$12/5h window in a ticket-cut burst. Worth having, nowhere near worth adopting a
provider for. **Calibration is the reason; budget isolation is a side effect**
— recorded this way because an earlier draft had them the other way round.

✅ **Jev (TypeSafe AI) is ADMISSIBLE as of 2026-09-21.** It was excluded hours
earlier on NFR-2's zero-retention half; NFR-2 now selects on performance alone,
so that bar is gone. **Admissible is not adopted** — FR-15's held-out set is
still the acceptance test, and the remaining objection is maturity rather than
policy: A
System One model: non-autoregressive, returns typed decisions with calibrated
probabilities, 70-500ms, $0.042/M input and output free (verified 2026-09-21).
One caution stands: it launched 2026-09-15, and this is an **unattended**
component where §3a's bias is boring and stable. **FR-26 blunts that
considerably** — if it disappears, sizing falls back to FR-15's free
deterministic signals and the below-threshold route is plan-it-and-review, so
its failure costs the classifier's marginal accuracy rather than the product.

**Direct or via a gateway — open, and now on COST alone.** Jev is on OpenRouter
as `typesafe/jev-1.13` at the same price, which is useful for comparing several
classifiers and would collapse two credentials into one. The argument against a
gateway was that NFR-2 bound every party in the data path; **NFR-2 selects on
performance as of 2026-09-21**, so a gateway costs no verification. What remains
is that GOAT is $10/month flat against per-token, which FR-6 measures once each harness's
runs carry a cost (*Updated (2026-10-07):* omp's runs are priced from tokens × the plan's rates
(FRG-57), as the opencode fallback's must be (FRG-65); the retired Command Code CLI adapter is removed after FRG-65. *Updated (2026-10-05):* this
named OpenCode Go).

⚠️ **Pin the version either way** — `~typesafe/jev-latest` floats, and a
floating id lets the model change with no configuration edit, which contradicts
FR-14's premise that the model IS configuration.

**The rung, per `engineering-defaults`' own test.** It quotes Anthropic:
**workflows** are *"LLMs and tools orchestrated through predefined code paths"*,
**agents** *"dynamically direct their own processes and tool usage"*. Forge
Wingman's agent is squarely the second — and that agent is **the harness's**, not
ours (*Updated (2026-10-07):* this said opencode's; `adr/0015`). The orchestration already exists as a third-party harness we invoke, so a
graph engine would be orchestrating an orchestrator.

> ⚠️ **This reaches the same conclusion as Forge Octant's `adr/0003` from the
> opposite premise, and the difference matters.** That product's argument is that
> *the model never picks the path*. Here the model does pick the path — we simply
> do not own the layer where it happens.

**Superseded (2026-10-07) by `adr/0015`, in its mechanism:** caching is per harness
adapter, and the runner measures that the stable rules prefix (FRG-50) holds under
each. omp's static prompt precedes its per-directory block, so it caches across
directories on its own.

~~**Superseded (2026-10-05) by the record then numbered `adr/0015`, in its mechanism:** the `x-opencode-session`
header below was opencode's. Under Command Code a per-run HOME and
`--resume <sessionId>` keep a phase's prefix warm within a run; whether a retry
reuses the original run's cache is unmeasured, so the ticket-keyed bullet is
unverified.~~ The throughput argument stands.

**Prompt caching is a throughput mechanism, and it constrains the projection.**
The provider exposes a *Cached Read* price on every model and asks for one thing:
*"Send a stable session ID in `x-opencode-session` for each conversation so we can
optimize routing and prompt caching"* (verified 2026-09-21). Three consequences:

- **The session id is keyed on the TICKET, not the run.** FR-24's retry is a new
  run on the same ticket with a note appended, so a ticket-keyed id lets the
  retry hit the prefix the original warmed. The id is a caching hint and carries
  no identity, so this does not blur two run records — they stay linked by run id.
- **Keyed per PHASE as well**, because FR-19 emits a full projection for plan and
  a trimmed one for build. Two different prefixes are two different caches.
- **It stretches the ALLOWANCE, not the cash.** The rule stack is about
  $4.82/month uncached and $0.96 cached — a rounding error against NFR-1's $20.
  What matters is that NFR-1 names the allowance windows as the binding
  constraint, so a 5x cut on the largest token line is roughly 5x more runs before
  FR-22 starts deferring. Caching is what decides how soon the budget stalls.

**Evaluation is the run record, not a tracing vendor.** FR-6 already persists model
per phase, tokens in/out/cached, cost, duration per phase and outcome — which is
also what FR-21's ADMISSION gate reads, since a fabricated value or a runaway
tool-call count is only visible in the record. *(Amended 2026-09-22: this cited
FR-21 promoting a challenger on rewrite rate over ≥10 sampled tickets.
Champion-challenger was superseded, and the dependency on FR-6 is STRONGER rather
than weaker — admission needs per-run evidence.)* *(Amended 2026-10-14: the
record also carries the files each phase's agent read and the largest context any
one request read, and a build phase that completes a run of requests with no file
change is cancelled while it runs and ends as `agent-no-progress`, unless a real
agent failure or the timeout ended it first — a loop over reading is otherwise
indistinguishable from slow work over a large context in the token totals.)* Langfuse would be a
second copy of data the product must hold anyway. It stays available — it is
OTEL-native, so Go exports to it — if tracing is ever wanted beyond the record.

## Infra

| Concern | Choice | Cost |
|---|---|---|
| run records | **Firestore** — 1 GiB, 50k reads / 20k writes **per day** | $0, three orders of headroom |
| completions | **Cloud Storage**, `age: 90` + `Delete` lifecycle rule | $0 within 5 GB-months |
| projections | **Cloud Storage**, `projections/<sha>/`, published on every push to the rule stack, never expired | $0 — ~0.3 MB a push; `adr/0012` |
| dispatcher | Cloud Run **job** | $0 — seconds, 96×/day |
| surface | Cloud Run **service**, scale to zero | $0 at a few requests/day |
| runner | **GitHub Actions**, per target repo | $0 public; metered private |
| schedule | **Cloud Scheduler** — 3 jobs free per *billing account* | $0 |
| auth | **IAP** | see `adr/0007` |
| IaC | **OpenTofu** from the first deploy | `adr/0008` |
| images | GHCR, per `engineering-defaults` | $0 |
| dev loop | `make dev` · `make ui` (process-compose); Vite HMR, `air` for Go | $0 — local only, per `engineering-defaults` §Local DX |

*Every figure verified 2026-09-21 against the vendor's own page, except Cloud Run's
own free tier — `cloud.google.com/run/pricing` redirects in a loop, and the PRD's
recorded 180,000 vCPU-seconds disagrees with a secondary source's 240,000. Nothing
here turns on it.*

⚠️ **NFR-7's 90 days is really 97 unless soft delete is disabled.** Cloud Storage
soft-deletes for 7 days by default and the bound *"exists for privacy, not cost"* —
so the bucket disables soft delete, or the requirement is restated. Disabled, on
the requirement's own wording.

⚠️ **The retention bound is enforced by configuration, which is the point.** A
lifecycle rule cannot be forgotten the way a scheduled delete job can, and there is
no code path to review.

**FR-1's 15-minute tolerance pays twice.** It was written to permit polling; it is
also what keeps Cloud Scheduler inside three free jobs and the dispatcher's
invocation count trivial. A 5-minute poll would triple the invocations for latency
the requirement says it does not need.

## Architecture

`architecture-v1.svg` — boxes are containers, and each box's stack is drawn as
layers so a *missing* layer is visible rather than hidden behind a framework name.
It is the only diagram in this product that names technology.

## Open

| # | Item | Blocks |
|---|---|---|
| 1 | **Superseded (2026-09-23):** the probe ran — series 8 verdict in `three-trap-probe-v1.md`; its two protocol lines are not yet in the projection. ~~FR-19's three-trap probe has not been run; the trimmed projection is unproven~~ | Phase 2's first ticket |
| 2 | **Updated (2026-09-25): first full run measured** — one size-S ticket (no plan phase): build 4m13s, whole run 7m06s, ~8 billed runner minutes (each job rounds up to the minute), so ~250 runs/month fit a private target's free 2,000. One sample: close at ≥10 runs per size, with p90 for the per-run cap and the mean for minute budgets. ~~probe cells ran **0.9–8.1 min, median 5.5**, so the ~30 min figure is falsified — but a full plan-build-PR run is still unmeasured, and it decides whether the second run tier is free or metered. Run duration is assumed at ~30 min and has never been measured~~ **Updated (2026-10-17): closed for S and M** — the sum of each run's recorded phase durations on its last attempt (S n = 17, M n = 18; L has 3, so it stays open): **S mean 18.1 min, p90 32.3 min; M mean 46.7 min, p90 57.9 min**. These are phase sums, not wall clock or billed minutes (each job rounds up), so the per-run cap should read the p90 and the minute budget the mean once billed minutes are recorded per size. | nothing; FR-6 records it and NFR-4 says measure before tuning |
| 3 | FR-20's PR actions need a scoped GitHub credential for the operator; the scope set is enumerated but not created | the retry-and-act phase only |
| 4 | **The decision seam's provider is admissible but unproven.** Jev fits FR-15's shape exactly and NFR-2 no longer bars it, but it has not been scored against the held-out set and it is six days old | nothing — FR-15's deterministic signals run first and free, and the classifier decides only the remainder |
| 5 | **Updated (2026-10-07):** the cost source is per harness adapter. omp's own figure is wrong (it charged peak rates off-peak), so its runs are priced from tokens × the plan's rates (`adr/0015`, FRG-57), as the opencode fallback's must be (FRG-65); the retired Command Code CLI adapter is removed after FRG-65. **Added (2026-10-05):** a Command Code run records a provider cost of 0, so FR-22's GOAT windows and NFR-1's per-run cost cap meter nothing until FRG-47 fills the cost from the CLI transcript's `costUsd` — the record then numbered `adr/0015` | enforcement of FR-22 and NFR-1's cost cap |
