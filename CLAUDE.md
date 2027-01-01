# forge-wingman — Claude Code conventions

Repo-specific conventions for working on this codebase. Global conventions
(git, PR workflow, code style) come from `~/.claude`'s layered config; this
file only holds what's specific to *this* repo.

## The harness builds by default; delegating to forge-wingman is an option

When a Claude Code or omp session takes a ticket or a phase (`/spec-plan`,
`/dev-build`, `/drive-phase`), the default is that this harness builds it: a
worktree off `main`, builders dispatched by `/dev-build`, and the owner reviews
and merges. Delegating to forge-wingman's runner (the Linear delegate, the plan
in the description) is offered at the same gate as an option, never as the
recommendation. Recommend it only when asked, or when the session is ending and
the ticket should keep moving without it.

*Superseded (2026-10-20): ~~default-recommend the separate worktree, agent-run
lane, because dogfooding the runner is the point~~. Owner's instruction: "when i
open claude code, or omp in interactive mode i want that harness to run
development tasks by itself, whereas there should be an option to delegate to
forge-wingman but its not the recommended". A judgment call.*

## Work-in-progress limits

At most **5 tickets in progress in the interactive lane** (you supervise, in
this directory or a worktree you drive) and **5 in the agentic lane**. Before
`/spec-plan` starts another interactive ticket, count the owner's In Progress
tickets in Linear that are **not delegated to the runner**: a run's ticket shows
In Progress from the claim that starts it, and the agentic lane already bounds it
through the dispatcher's review WIP. At 5, finish or park one first. The agentic
5 is the dispatcher's `ReviewWIP` (`internal/dispatcher/admit.go:86`), and it
counts the review queue of both lanes: every open PR awaiting the owner, the
runner's own included, so an interactive PR takes an agentic slot too and a run
can still start beside four open PRs. The live value is the owner's saved
Review WIP, or the `WINGMAN_REVIEW_WIP` key in `dispatcher_settings` until one
is saved; the code default is 3.

**The agentic limit started at 3 as a trial and was raised to 5 (set
2026-10-12)** (a judgment call: the owner preferred a high start and will
observe). Go higher
only when both hold: model quota is left over at the end of a typical day, and
quality holds at 5 (agent PRs merge without extra fix rounds or owner rework).
Propose the raise with that evidence; never raise it on throughput alone.

*(Owner's instruction, 2026-10-08; raised to 5, set 2026-10-12.)*

## Runs per repo: when to raise it

The per-repo cap (Config settings, FRG-175) starts at 5. Raise it one step at a time, toward 8
and no higher without a new decision, only when both hold: no more than 1 of the last 10 runs at
the cap stopped on `rebase-conflict`, and the review WIP limit is at least as high as the cap,
since more runs than reviewable PRs only builds a queue. Lower it after two rebase-conflict stops
in a day. The platform limit (20) is GitHub's Free-plan job cap and is not ours to raise.

*(Judgment call, owner's instruction 2026-10-19. Basis: of 59 runs so far, 1 stopped on
rebase-conflict and at most 2 ran at once, so 5 and 8 are untested.)*

## Tickets the runner will build

The runner reads only a ticket's title and description, and its build agent reads
this file as project memory, so the rules below reach the run.

- **State invariants, not just mechanisms.** When a ticket gives some calls a thing
  and not others, first name the state those calls share: a review fix round resumes
  the build session, so anything shaping that session's prompt must be identical on
  every round of it. *(Judgment call. Verified 2026-10-06: FRG-50's ticket said fix
  rounds get no rules; the build followed it and its own review flagged the break.)*
- **Making a per-attempt name fixed removes the uniqueness that made each create
  safe.** When a path or branch stops carrying the attempt id, re-check every create
  of it for a retry in the same change: `git worktree prune` then `add -B`, never
  `-b`. *(Judgment call. Verified 2026-10-06 on FRG-50.)*

- **A guard added in review that the ticket does not state goes into the ticket's acceptance
  criteria in the same change.** The Wingman review judges the code against the ticket text, so an
  unstated guard is flagged as scope the ticket never asked for; label the edit `Updated (<date>)`
  or `Added (<date>)` in the ticket. *(Judgment call. Verified 2026-10-15 on FRG-125: a state
  guard and an admission hold added after a mutation review were flagged until AC2 and a new AC6
  named them.)*

- **Name every state the feature can be in when it acts, and write an AC for each.** A build
  tests what the ticket names. Every owner fix after a PR opened, over the 10 most recent
  measured PRs, was `review-found`, and several were states the ticket never stated: a reply
  arriving after a run was withdrawn, an escape latch that must stay cleared, a switch re-read
  after a write (PRs 341, 346, 348). One AC per such state puts it in the build and in the
  reviewer's rubric. The shapes that recurred through 2026-11-18, by owner lines: a reply or
  retry arriving late or out of order; an input at its edge (empty, zero, CRLF, a deleted record
  in a batch, a percentage over 100); a budget or clock that runs out mid-step; a switch that is
  off. List each one the feature touches. A keyword check on ticket text does not find them: it
  flagged 19 of 26 reworked tickets and 4 of 9 clean ones (2026-11-30). *(Judgment call;
  classified from commit headlines, 2026-11-13.)*

- **Write each AC as a guard the build can break: a condition and its observable result.** 6 of
  22 `review-found` commits on those PRs were test-only, added after an independent review broke
  a guard and the suite stayed green (PRs 340, 341, 343, 348, 349). An AC in that form gives the
  build a test per guard, and the pre-open guard probe (Go: FRG-316; TypeScript: FRG-310)
  something to prove. Every call site, dispatcher case, request header and clamp a PR adds is a
  guard too: a test of the callee stays green when the call is deleted, so the test goes through
  the entry point and goes red when that line is removed (PR 361's review found nine that stayed
  green). A fake server that routes by prefix lets a request for the wrong resource pass, so a
  fake asserts the exact path and query it should receive (PR 361: reading a commit's statuses for
  `HEAD` instead of the sha stayed green). *(Judgment call; same classification, extended
  2026-11-14.)*

- **A record the runner writes is written within the limits its reader enforces.** The state
  record's reader capped its lists at 24 while its writer capped nothing, so a long agent reply
  produced a record the runner's own parser rejected (PR 360). Derive both limits from one
  constant and test that the writer's worst case parses. *(Judgment call; round-trip testing is
  the established idea. Verified 2026-11-14 on PR 360.)*

- **A time read from a stored record is checked against the clock before it is trusted.** A
  far-future `started_at` made a 90-minute budget never fire, which fails open (PR 360). *(Judgment
  call. Verified 2026-11-14 on PR 360.)*

- **An exported function checks the limits of what it is handed; its caller's clamp does not
  count.** `DecideFixRound` took a cap the loop clamped but a one-round caller did not, and a guard
  failure its doc called a `*StopError` came back as a plain error, so callers could not classify
  it (PR 360). Test it by calling the function directly with the worst value. *(Judgment call.
  Verified 2026-11-14 on PR 360.)*

- **A plan for an agent-lane ticket goes into the description, never a comment.** The run's
  `ticket.json` comes from Linear's description (`internal/dispatcher/linear.go`) and comments are
  never fetched, so a plan posted as a comment shapes nothing — write it into the description, and
  delegate by setting Linear's `delegate` to the agent id the job acts for (`LINEAR_DELEGATE` on
  `forge-wingman-dispatcher`). *(Judgment call. Verified 2026-10-15 on FRG-135.)*

- **Quote every string a drawing shows in the ticket's acceptance criteria.** The runner reads only the title and description, so a string the criteria do not quote is improvised: #259's build worded Statistics' definition and key from memory and was corrected to the drawn text. The screenshot run checks each straight or curly double-quoted string of a criterion with no negation cue against the text of the pages it shoots (`tools/shots/criteria.ts`), so double quotes mean "this text is on screen"; backticks and single quotes are never checked, and the page text is `innerText`, so screen-reader-only text counts and case is ignored. *(Judgment call. Verified 2026-10-27.)*
  *Updated (2026-12-01):* the check skips every criterion that contains no, not,
  never or without, and a string shown only after an action (a staged or saving
  state) never appears in the at-rest shots. Give such a string its own criterion
  without the negation, or put it in backticks and assert it in a unit test.
  *(Verified 2026-12-01 on #433: "Change not saved yet." and "Saving…" were
  reported missing.)*

- **Rewriting a ticket: diff the new text against the old before posting, and carry every sentence over.** FRG-234's rewrite dropped "on the phone the caption stays" and the build then removed the caption. *(Judgment call. Verified 2026-10-27.)*

- **Write every ticket lane-neutral: the same text must work for START and for an interactive
  `/drive-phase`.** Leave delivery wording out of the description ("Built supervised, not by the
  runner", "held for design review"): START reads no ticket wording and honours only the
  `wingman:hold` label (`internal/dispatcher/projects.go:20`), an opt-out and not a setup
  step, while the runner reads the sentence. State a blocker with Linear's blocked-by link,
  never as prose like "PR 255 is in review". *(Owner's instruction 2026-10-27: START needs no
  further configuration. Single source of truth is established; applying it to ticket text is a
  judgment call. Verified 2026-10-27: FRG-226, 231, 233 and 234 told the runner not to build
  them while START would have delegated all four.)*

- **A ticket whose change makes a document in `docs/` false names that document in an acceptance
  criterion, and the pass that sees its PR merge syncs the vault copy.** The runner edits only the
  repo copy, and an auto-merged PR gets no `/sync-docs` before it lands, so the vault, which is the
  source, keeps the stale text. *(Judgment call. Verified 2026-11-18 on #385, whose ADR 0022 and
  tech-design edits reached the vault a pass later; the same drift on #380, 2026-11-17.)*

- **A ticket whose change reaches what a workflow job receives names the existing path for it and
  ends with "Do not edit anything under `.github/workflows/`."** The runner meets a criterion by the
  shortest edit, and a job's inputs live in a workflow, so an unnamed path sends the build into
  `run.yml`. Unless `held_workflows` allows that edit, it is put back and the criterion stays unmet
  (a run that changed nothing else stops with `workflow-change`); an allowed edit waits for the
  owner. *(Judgment call. Verified 2026-11-19 on FRG-342, which edited `run.yml` to pass a model the run row already carries; FRG-332 named a
  workflow file outright, 2026-11-16.)*

- **A ticket mixing code and workflow edits is split before it is delegated,** unless the target's
  `.wingman/checks.json` lists `held_workflows` and the workflow is one a build may edit (README).
  Otherwise a run drops any `.github/workflows/` edit and one criterion naming a workflow file makes the whole ticket the owner's: put the code criteria in the ticket the runner builds, with the
  exemption sentence, and the workflow criteria in a separate ticket for the owner. **A
  blocked-by link names a code dependency only, never a ticket waiting on live legs:** a merged
  PR's ticket stays In Review until its live legs run, and the dispatcher treats a blocker as open
  until Done, so such a link holds the dependent ticket indefinitely. *(Judgment call. Verified
  2026-11-16: FRG-332's workflow criterion made it undelegable, and FRG-321, merged but In Review
  for live legs, blocked it.)*

- **Combine cohesive work into one ticket up to size M rather than filing several S tickets.**
  Each run pays a fixed cost per PR: CI, the review pass, a merge and deploy, and a rebase when
  two tickets touch the same files. Run time alone does not favour it (median 52 min for an S
  run to its PR against 117 for an M, which adds the plan stage), so the saving is per PR.
  Combine only work that shares a screen or package and a reason to change; never exceed M,
  and keep each acceptance criterion separately verifiable. *(Judgment call, owner's instruction
  2026-11-05; the batch-size trade-off is Reinertsen's U-curve, transaction cost against holding
  cost. Measured 2026-11-05 over 83 S/M runs.)*
  **Combine INTO a surviving ticket, never into a new one:** rewrite the oldest ticket of the set
  with every criterion carried over verbatim, then fold the others into it (Linear mechanics:
  `base/stacks/linear.md`). Filing a new ticket turns N tickets into N duplicates plus one.
  *(Judgment call, owner's instruction 2026-11-06, after combining five tickets into two new ones
  left five duplicates in Phase 5's view.)*

- **A ticket that grounds at L is split into M tickets before it is built, in either lane.** START
  can delegate any ticket, and a run's whole PR has 120 minutes: build 90, review with its fix round
  22, an 8-minute reserve (`internal/runner/loop.go:29-47`). The only L sample, a p90 of 52.6 minutes
  over 3 runs, is too thin to size a run by, and an L diff is harder to review. Split along a contract both
  halves can test against (a fixture, an API shape), keep the original ticket as one half, and
  block the other on it. *(Judgment call, owner's instruction 2026-11-06, after FRG-297 grounded at
  12 files and was split into FRG-297 and FRG-298. Updated (2026-11-17): the run cap is 120 minutes,
  so the split rests on review difficulty and the thin sample, not on the old 90-minute cap.)*

- **A ticket is sized by the sizer's rule, not by hand.** The sizer counts acceptance criteria
  (`internal/dispatcher/sizer.go:12-20`): with no doubt signal, S up to 4 and M up to 6; with one
  doubt, M only up to 4; anything else is L. A doubt is a risk word in the title or criteria
  (schema, API, auth, or money words such as price or cost) or criteria naming two modules. So
  write at most 6 criteria for an M with no doubt, at most 4 with one, and never label a size the
  sizer would not give. Leave the `size:` label off and check with `runner size` before
  delegating, then read `sized_by` on the first run. *(Judgment call on the policy; the thresholds
  are code. Verified 2026-11-16: an 8-criteria ticket labelled M was sized L when unlabelled, built
  11 files and stopped on a workflow edit. Updated (2026-11-19): FRG-342's 5 criteria were sized L
  because "price" counted as a money doubt.)*
  *Updated (2026-12-01):* the doubt words reach further than they look:
  `permission` counts as auth, `endpoint` and a route such as `PUT /` as API,
  `budget` as money, and a criterion naming `.github/workflows/` beside
  `dispatcher`, `runner`, `web` or `inbox` names two modules. Put the closing
  workflows sentence under a `## Constraints` heading, outside the criteria.

- **Before delegating a ticket you wrote, an independent agent reviews it against the code.** It
  gets the ticket text and the repository, never your reasoning, and answers per acceptance
  criterion: which existing callers, accounts, records or states the criterion changes, whether any
  of them breaks the stated outcome, and which states the ticket leaves unnamed. Fix the ticket on
  a real finding, then size and delegate it. The sizer checks the ticket's shape; this checks what
  it says. *(Judgment call. Verified 2026-11-30 on PR 422: a criterion left out pull requests a bot
  opened, the runner's own are opened by its App, and the build followed it; about 200 owner lines
  fixed what a read of `internal/dispatcher/github.go` before delegating would have caught.)*

- **Edit a ticket before delegating it: a claimed run never re-reads it.** The run copies the
  ticket's title and description onto its run row at claim, and the plan and build read that copy,
  so an edit made after the claim changes Linear and nothing else (the surface shows the stale
  copy). To change a delegated ticket mid-run, cancel the run's workflow (`gh run cancel`), wait
  for the row to read `stopped`, then `runner requeue`; the next poll refreshes the copy.
  *(Judgment call. Verified 2026-11-10 on FRG-319: a 10% to 20% edit never reached the plan
  already running; FRG-317 will make the runner flag such a change.)*
  *Updated (2026-12-01):* a run whose plan stage finished keeps its plan and its
  old ticket copy through a requeue (`RefreshQueuedTicket` refreshes only a queued
  run with no plan), so re-plan it with `runner requeue -run-id <id> -replan`,
  which clears the plan and lets the next poll refresh the copy.
  Put `wingman:hold` on a delegated ticket before editing it; the label stops a
  queued or planned run only once FRG-389 merges. *(Verified 2026-12-01 on FRG-376
  and FRG-377, each claimed mid-edit.)*

## Fixing a runner PR: add commits, never rewrite the agent's

Fix a runner PR with new commits on top, each with `Rework: review-found` or `Rework: owner-change`
in its body. A rebase keeps each commit's author and is safe. Never squash or re-author the agent's
commits: the rewrite rate counts a commit as the agent's only when GitHub's author login for it is the
runner's, so a squash turns the agent's lines into owner lines. *(Judgment call from a measured effect.
Verified 2026-10-15: squashing the runner's commits on PR 141 made the first live poll read 0 agent
lines and 4,715 owner lines for it, and the trailing-10 rate 110.4%.)*

**The rewrite rate counts only owner lines added after a runner PR opens, so it does not compare with
interactive builds.** An interactive build is reviewed and fixed before its PR opens and has no run
row, so none of its rework is measured. A runner PR is reviewed after it opens, so all of its rework is.
On PRs 360-364 the comparable share (fix lines after an independent review, over build lines) was
about 16% for three runner PRs and 22% for one interactive build. To lower the rate, move the review
before the PR opens, not the build to interactive. *(Judgment call from a measured sample of four PRs,
2026-11-14.)*

**What the rewrite is made of (measured 2026-11-30, PRs 340-382, 4,221 owner lines, all
`review-found`).** 82% sits on PRs whose pre-PR loop stopped short and opened a draft the owner then
fixed; 64% is test lines. By cause, each commit counted whole: a state or ordering the ticket never
named 2,763 lines, a limit not enforced at the function itself 686, a guard no test breaks 487, a
red mechanical gate 71. The AC-as-guard prose rule (2026-11-13) did not stop the third recurring in
PRs created after it, so the levers are a loop that finishes inside its time, probe mutations for
the shapes the survivors had, and a probe that requires an exported function's test at zero,
negative and over-cap values, not more ticket prose. *(Judgment call; classification by commit
headline and diff skim.)*

## Walk agent-built changes in auto mode

When reviewing a change an agent built in this repo, run `/changes-walkthrough` in
**auto** mode first: every file walked in data-flow order, the mechanical checks per
file (mutating the guards in changed lines, caller-to-callee, comment budget, consumer
counts), every local finding fixed and re-verified, and trade-offs batched into one
picker. Recommend `auto` first at the walk's start gate; the file-by-file human read
stays one tap away.

*(Owner's instruction, 2026-10-04.)*

## Front-end PRs: design first, screenshots last

A PR held for the owner as a front-end change (`cmd/surface/`, `web/`) is walked in this order:
the owner finalizes the design, and may change it, so ask "is the design final?" before any
sweep; then `/fe-sweep` on the final design; then `/fe-evidence`, which captures the s, m, l, xl
Chromium shots of each state the PR touches at that head (s is the current iPhone Pro Max,
Playwright's `iPhone 17 Pro Max`, 440x763 at scale 3; then 768x1024, 1024x768, 1280x800; every band
at its full viewport, uncropped unless the state is one modal or card) and attaches them to the PR
body as one table; then `/pr-review` last, since its fix commits are the only remaining edit and a
fix that changes rendering means re-capturing. This is the product's own flow for the
repositories it builds in.

Before merging any PR that changed a document the vault also holds (`docs/`), run
`/sync-docs forge-wingman` from forge-vault. The vault is the source and the repo's copies
drift: on 2026-10-17 four documents differed after runner PRs edited their repo copies. A
drawing is synced at its own end, by forge-vault's `/proto-draw`.

*(Judgment call, owner's instruction 2026-10-15, superseding 2026-10-13's "sweep first, review
second" and the same day's "review before evidence"; no authority prescribes the order. The
`/sync-docs` step is the owner's instruction of 2026-10-17.)*

## Merging PRs for the owner

When the owner asks me to merge a PR in this repo, I run `gh pr ready` and
`gh pr merge --squash --delete-branch` myself instead of handing the commands
back. Only when ALL hold:

- the owner has said to merge THAT PR, after seeing what I verified (the
  claims checked against the code, the CI result);
- CI is green on the current head sha, re-read just before;
- the PR is in alvintoh/forge-wingman, never another repo.

This needs a permission rule, because the auto-mode classifier blocks
`gh pr merge` as "merge without review" and CLAUDE.md cannot override it:
allow `Bash(gh pr merge:*)` for this repo only. Without the rule I print the
commands instead.

*(Judgment call, owner-confirmed 2026-10-01: "why keep asking me to do it".)*

- **Merge two ready PRs one at a time.** Merge one, run `gh pr update-branch` on
  the other, and merge it only once go and web are green on its new head; the
  `protect-main` ruleset requires checks run on the current `main` (strict since
  2026-12-01). *(Established: the "not rocket science rule", keep `main` always
  passing by testing each merge against the current `main`, which merge queues
  and GitHub's up-to-date requirement enforce. Verified 2026-12-01: #426 and #428
  each passed alone, and together declared `captureLogs` twice in one package.)*

## What waits for the owner

A front-end runner PR while its project's Front-end changes switch is off, one whose
review graded a finding high, one that changes `.wingman/checks.json`, a path it
protects (the cloud setup and the code that decides what may merge) or a migration that is
already on the default branch or not known to only add things, and one that changes
anything under `.github/` wait for the owner's merge. The last holds in every repository,
with or without a checks file. Findings graded med
or low, a finding that disputes the ticket, size L and the review sample merge themselves once go
and web pass; a failing check, a changed ticket and an unconfirmed decision still hold,
because none can merge safely. Of the review's own reporting only a high finding
holds: `pr-review-post` adds `wingman:needs-owner` and requests no merge, and
takes the label off an eligible PR once a newer head's review grades none high, unless
it changes a protected path, a waiting migration or `.github/`, or left generated files
out of its diff. The specialist
and risk holds are gone and the rewrite rate is a guideline only. A run's own workflow
edit is put back and quoted in its PR body, which holds nothing; a run that changed
nothing else stops with `workflow-change`. Where the checks file lists `held_workflows`, as this
repo's does (`ci`, `agent-image` and the two deploys), a build keeps its edit of any other workflow, and that PR waits like every change under `.github/`. `ci.yml` runs from the PR's own copy, so a PR
that edits it runs its own required checks, which is one reason such a PR waits. GitHub has its
own check of this, `owner-paths` (`infra/README.md`): the owner approves the newest commit, then
re-runs it.
*(Owner's decision 2026-12-30: every change under `.github/` waits, since jobs that hold keys run
its workflows and actions. It supersedes the 2026-12-01 decision that let a workflow edit merge
itself.)*

- **A new workflow trigger needs the repo's Actions policy.** The repo is public, and since
  GitHub enforced its default policy on 2026-12-02 a workflow whose event the repo's policy
  (id 19596, Settings → Actions → Policies) does not allow fails at startup, with the reason
  shown only on the run page. Add any new event to that policy's allowed list in the same
  change. A second policy (id 45318) lets only the `held_workflows` files start on a push or a pull
  request, so a workflow that needs either joins both lists (`infra/README.md`). *(Verified 2026-12-03: pr-review, automerge-withdraw and evidence-cleanup failed at
  startup from 22:45 UTC until the policy allowed `pull_request_target`.)*

## Hardening has a stopping rule

A phase closes on its exit gate, never on an empty hardening list: a sweep always finds
more. A hardening ticket is filed into the current phase only when a live path can
trigger the defect today (a real caller, run, event stream or reply reproduces it) and the
ticket says which. A defect with no live trigger, such as a bound a validated input
already keeps or a function every caller passes a constant to, goes on the PRD's parked
list with no ticket. Run one hardening sweep per phase.
*(Judgment call, owner's question 2026-12-08: "otherwise we keep hardening it". The
live-trigger test is the base rule that a guard is speculative until a caller can trigger
the hazard; one sweep per phase is a choice, not a cited number. Verified 2026-12-08:
of six sweep tickets, three had a live trigger and three guarded already-validated data.)*

## Reviews in this repo

This repo has no `claude.yml`, so an `@claude` comment triggers nothing. Its reviewer is
`pr-review.yml` (the `wingman-review` status), which skips drafts and runs on ready, reopen
and, for `wingman/` branches, every push. To get a draft reviewed, mark it ready; this replaces
the work profile's `@claude` request for this repo.

*(Verified 2026-11-15 on PR 368: the `@claude` comment started no workflow, and marking the
PR ready produced the review.)*

A follow-up PR for a gap in an already-merged ticket is graded against the ORIGINAL ticket's
criteria, so a one-line fix reads high ("criteria 1-5 not implemented"). Read the review's own
summary line and the checks, then the owner merges; do not widen the diff to satisfy it.
*(Judgment call. Verified 2026-12-21 on #536 and #537: both read "high" for criteria they never
claimed, with the summary "clean" and every check green.)*

## Applying OpenTofu for the owner

When a change needs `tofu apply`, I run it myself instead of handing the command back. Only when
ALL hold:

- the owner approved the change (merged its PR, or said to apply it);
- I save the plan with the runbook's targets (`tofu plan … -out=<file>`) and it shows exactly the
  intended change: no replace, no destroy, no resource the change did not name;
- I apply that saved plan file, never a fresh `tofu apply`, so what runs is what was read;
- I read the resource back afterwards and report the value, not the apply's exit code.

A plan that differs in any way stops for the owner, with the plan pasted. *(Owner's instruction
2026-11-04: "codify to run it for me instead of me running it myself"; first done on FRG-200, a
one-attribute targeted plan.)*

## omp is the default harness, and a fallback needs evidence

A plan's harness is **omp** unless omp cannot reach the model. Establish that by
reading omp's own provider registry (the provider id, and the `envVars` it reads)
and then running the model *through omp* — never from our adapter's map, which
lists only what a plan has been given: it had one entry, so the
Gemini plan defaulted to opencode, although omp's built-in `google` provider
drives that model natively (`google-generative-ai`) on the same `GEMINI_API_KEY`
the repository secret already uses.

A fallback that cannot serve the model is worse than none — it reads as coverage
while covering nothing, and has to be maintained as if it worked. opencode's
OpenAI-compatible path cannot complete a tool call against Gemini at all: a
thinking model returns a `thought_signature` with every call, which that layer
never echoes, so each second turn fails.

*(Owner's instruction, 2026-10-11; verified live on gemini-3.8-flash through omp
and through opencode the same day.)*

## Concurrency and parallel work

**Five in flight is this repository's ceiling, and it is not a quota.** Issue up to five
independent tool calls or subagent spawns at once rather than waiting on each, and
when one finishes start the next without being asked. Serialising independent work
is a defect to fix, not a safe default. Idle only on a real dependency (a result
you need), an outward action the owner owns, or a gate whose answer is genuinely
theirs.

**This holds whatever harness a run uses, because it is a rule and not a setting.**
omp exposes no agent, task or tool concurrency limit — the numbers that look like
one govern background jobs (`async.maxJobs`), a judge/completion worker pool, and
the `task` tool's own subagent queue. Read the registry of whichever harness a plan
names and expect the same, so a fallback harness needs no extra configuration. The
only serialisation is per tool: a tool declaring itself exclusive runs alone, and
omp's `edit` and `todo` do because they mutate shared state, so a batch of edits
serialises while reads, shell calls and subagent spawns run together.

*(Judgment call, owner's instruction 2026-10-18: five is a chosen working number,
not a harness limit. Verified against omp 18.7.0's `omp config list` and its
`dist/cli.js`.)*
