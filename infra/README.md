# infra

OpenTofu for the project's stores and the keyless identities GitHub Actions runs
under. The state bucket `gs://forge-wingman-tfstate` is bootstrapped by hand
and is not managed here. OpenTofu reads the application-default login, not the `gcloud` one,
and that login takes its quota project from the configured project, so both come first.

```sh
gcloud config set project forge-wingman
gcloud auth application-default login
tofu -chdir=infra init
tofu -chdir=infra plan
tofu -chdir=infra apply
```

## Identities

Each service account is bound to the workflow files whose jobs may impersonate
it, matched on the token's `job_workflow_ref` from `main`. Those bindings follow
the repository NAME (`github_repository`) while the provider's condition follows
its numeric id, so a rename or transfer fails closed until the variable is updated.

No binding admits a job by repository alone, so a job in any other workflow of
this repository — the model's included — cannot become the runner.

| Service account | Workflows | Grants |
|---|---|---|
| `runner` | `run.yml`, `infra-smoke.yml` | Firestore read/write, completions create, projections read |
| `wingman-model` | `model.yml`, `model-smoke.yml`, `fix-round.yml`, `rebase-repair.yml` | completions create, projections read |
| `wingman-publisher` | any job of the rule stack on `main` | projections create; get and overwrite of `projections/current` only |
| `wingman-pr-review` | `pr-review.yml` | read of `linear-review-client-id` and `linear-review-client-secret`; read of the Firestore documents in the `forge-wingman` database |
| `wingman-plans-refresh` | `plans-refresh.yml` | Firestore read/write on the `forge-wingman` database, as the runner has it; no storage, secret or Cloud Run grant |
| `wingman-surface-deploy` | `deploy-surface.yml` | push to the `forge-wingman` registry; deploy of the surface service, acting as `surface`; the state objects under `infra/`; the reads a plan of the surface needs ([Deploy](#deploy)) |
| `wingman-dispatcher-deploy` | `deploy-dispatcher.yml` | push to the `forge-wingman` registry; deploy of the dispatcher job, acting as `dispatcher`; the state objects under `infra/`; the reads a plan of the job needs ([Deploy](#deploy)) |

The publisher is the one identity for another repository: the rule stack, which is
private, so nothing here names it. It has its own provider, `rule-stack`, whose
condition pins the rule stack's numeric id (`rule_stack_repository_id`), the owner
and `refs/heads/main`, and its binding matches that id rather than a workflow file.
The `github` provider never admits it. That one admits this repository, and a second
repository only when the owner names it ([A second repository](#a-second-repository)).

## Repository variables

Set from the outputs after `apply`:

| Variable | Output |
|---|---|
| `GCP_WIF_PROVIDER` | `workload_identity_provider` |
| `GCP_SERVICE_ACCOUNT` | `runner_service_account` |
| `GCP_MODEL_SERVICE_ACCOUNT` | `model_service_account` |
| `GCP_PR_REVIEW_SERVICE_ACCOUNT` | `pr_review_service_account` |
| `GCP_PLANS_REFRESH_SERVICE_ACCOUNT` | `plans_refresh_service_account` |
| `GCP_SURFACE_DEPLOY_SERVICE_ACCOUNT` | `surface_deploy_service_account` |
| `GCP_DISPATCHER_DEPLOY_SERVICE_ACCOUNT` | `dispatcher_deploy_service_account` |

`WINGMAN_ACCOUNT` is set by hand, not from an output: it must name the repository's
owner. When it does not, run.yml's ticket, model and pr-meta jobs refuse to run and
the record job records identity-mismatch.

The ticket, pr-meta, record, record-plan-stage and record-fix-rounds jobs also refuse a run
queued for another repository than the one they run in (`GITHUB_REPOSITORY`, which GitHub sets):
the job fails, logs `runRefused` with `repository-mismatch` or `repository-unknown`, and writes
nothing to the run. Rename a repository only once its runs have ended: rows keep the old name,
so a run queued before the rename cannot be requeued or retried after it.

The keys below are secrets of the `wingman` environment, not of the repository
([Workflow keys](#workflow-keys)).

`GEMINI_API_KEY` is the Google Gemini API key the free-tier plan
runs on. It is set by hand, like the other keys, and a run reaches it only when its
own plan's allowance is spent and the dispatcher moves it to the free tier
(`last_resort_plans` in `internal/providers/providers.json`). It needs no paid Gemini
plan: the free tier is reached with the key alone. Until it is set, a run that falls
through to the free tier stops as credential-absent rather than starting.

`OPENCODE_API_KEY` is the OpenCode Go key every model slot runs on
(`paid_plans` in `internal/providers/providers.json`). Go refuses a model until the account's
privacy settings allow it, and the run then stops as provider-setting, naming the
setting to change.

A second paid plan is added by hand: its entry in `internal/providers/providers.json`
(base URL, key secret name, windows, rates, harnesses and the `models` a run moved onto it
starts on), its name after the first in `paid_plans`, its key as a secret of the `wingman` environment
that each calling job passes by name and each job running an agent reads, and an owner
`runner plan-define` record for it, with `runner plan-optin` as well where it bills per token.
Until the secret is passed a run moved onto the plan stops as credential-absent. Do not enable
a plan before its unattended-use terms are ruled on.

A harness whose CLI is not open-source needs `runner plan-optin -provider <name> -harness <name>`
as well, and even then it runs only for a command that reads the plan record — the owner's own
`runner plan-smoke` or `review-smoke`, run where `GOOGLE_CLOUD_PROJECT` is set. A build or PR-review job holds
no plan record and never reads opt-ins, so it never selects one: it runs the plan's next harness instead, and
`runner plan-list` shows each plan's harnesses with their licences, open-source pairs first.

`WINGMAN_DISPATCHER_RUN_URI` is the dispatcher job's Cloud Run run endpoint, which
run.yml's `record-plan-stage` job calls to wake the dispatcher for the build stage
(`https://<region>-run.googleapis.com/v2/projects/<project>/locations/<region>/jobs/forge-wingman-dispatcher:run`,
the `dispatcher_run_uri` local in `dispatcher.tf`). The plan stage is inert until
the dispatcher sends `stage=plan`, and that wake needs the runner identity to be
able to invoke the job.

`WINGMAN_PR_REVIEW_MODELS` is optional: the models `pr-review.yml` reviews with, in order,
comma-separated provider/model. Unset, it reviews with
`opencode-go/muse-ember-1.1`.

`WINGMAN_LEADERBOARD_URL` is optional: the Coding leaderboard `plans-refresh.yml` reads. Leave
it unset to use the endpoint built into the runner (`internal/planrefresh`); a set value
overrides it. `WINGMAN_FEED_URL` is ignored: the free feed was removed, and the workflow still
passes the variable to a flag the runner accepts, logging `plansRefreshFlagIgnored` when it is
non-empty. Delete the variable.

`WINGMAN_AGENT_IMAGE` is required by the build and plan stages and optional for the rest:
an agent image pinned by digest that provides omp, git and sh. It runs those
stages' agent CLIs, and those of `pr-review`, `review-smoke` and `plan-smoke`, in a
container of that image, which mounts only the worktree (an empty scratch directory for
those three), the harness home and the git common directory; the build and plan stages run the CLI's version command in that
container, over those mounts, before the first agent round, so an image missing the
binary stops the run with stop reason `agent-container`. Unset, the build and plan stages
refuse to start, and `pr-review`, `review-smoke` and `plan-smoke` run their agents on the
runner.

`WINGMAN_AGENT_EGRESS` is `on` or `off`, where empty is off, and it needs
`WINGMAN_AGENT_IMAGE` set — a stage refuses `on` without an image. It applies to the
build and plan stages only; `pr-review`, `review-smoke` and `plan-smoke` take no egress
setting and stay on the default network. `on` confines that container to the API hosts
of the plans its models name, through a proxy: it reaches those hosts, reaches nothing
else without the proxy, and resolves no public name. `off` leaves it on the default
network. Set it to `off`, or unset it, to undo.

Dispatch the `agent-probe` workflow to prove both. Its `probe` job runs a command the way
an agent is run, from the same job, and it must read no credentials file and write none of
the step's file-command files; its `egress` job proves the container reaches its model
API host through the proxy, and nothing else without it. Both take the image from
`WINGMAN_AGENT_IMAGE` unless the dispatch input names one.

The rule stack's publish workflow needs two variables on that repository:

| Variable | Output |
|---|---|
| `GCP_WIF_PROVIDER` | `rule_stack_workload_identity_provider` |
| `GCP_PUBLISHER_SERVICE_ACCOUNT` | `publisher_service_account` |

## Workflow keys

The App key and the model keys are secrets of one GitHub environment, `wingman`, whose
branch rule admits `main` only. A repository secret is readable by a workflow on any branch;
an environment's is given only to a job that names the environment, and GitHub refuses that
job before its first step when the run's ref is not `main`. A `pull_request` run's ref is
`refs/pull/<n>/merge`, so it is refused; `pull_request_target` and `schedule` run on `main`,
`workflow_dispatch` on the branch it is dispatched on, and a called workflow on its caller's.

| Key | Read by | Where its value is |
|---|---|---|
| `WINGMAN_APP_PRIVATE_KEY` | `run.yml` pr, note-fix-rounds and repair-push, `fix-round.yml` push, `pr-review.yml` post, `automerge-withdraw.yml` | Secret Manager, `github-app-private-key` |
| `OPENCODE_API_KEY` | `model.yml`, `fix-round.yml` round and push, `rebase-repair.yml`, `run.yml` repair-push, `pr-review.yml` review, `plan-smoke.yml`, `review-smoke.yml` | Secret Manager, `opencode-api-key` |
| `GEMINI_API_KEY` | `model.yml`, `fix-round.yml` round and push, `rebase-repair.yml`, `run.yml` repair-push, `plans-refresh.yml` | Google AI Studio; GitHub never shows a stored value |

No workflow reads `COMMANDCODE_API_KEY` or `LLM_STATS_API_KEY`, so they are deleted, not moved.

A job that reads a key says so in this block, and `cmd/runner/workflow_secrets_test.go` fails
when one does not:

```yaml
environment:
  name: wingman
  deployment: false
```

`deployment: false` gives the job the keys without a deployment record on each run. The same
test fails when such a job restores a shared cache, uses an action the test does not list, or
asks the App for more than contents, pull requests and metadata.

A job that calls a workflow cannot name an environment, so the called job does. The caller
still passes each key by name: GitHub gives the called job an empty value for one it does not.
Add no required reviewer, wait timer or custom protection rule to the environment: the first
two stall every job that names it, and the last fails every job that sets `deployment: false`.

What this does not stop: a workflow change that merges into `main` runs with the keys. Once
the App has no Workflows permission (step 7 below), a merge is the point where one is trusted;
until then a branch's own workflow could pass the checks and merge itself.

### One key per use

Keep one current key for each use, and copy it rather than making another. Before creating a key,
look in the table above for the one that does the job already; its value is in Secret Manager, so
a place that needs it gets a copy from there.

- Another project the runner builds needs copies, never new keys
  ([Adding a project](#adding-a-project-in-order)).
- Create a second key for the same use only to replace the first, and finish by deleting the old
  one everywhere it was made or saved: the console that issued it, Secret Manager and your
  downloads.

### Replacing a key

One OpenCode key serves every project the runner builds. It is the runner's alone: the owner's
interactive tools and a product's own service each use a key of their own, so replacing or
cancelling one stops nothing else. Every project uses the one GitHub App too ([the App
key](#the-app-key)).

Secret Manager holds the value and each repository's `wingman` environment holds a copy, so a
replacement goes to Secret Manager first and then to every listed repository. Run each block in
your own terminal, never in a chat or an agent's session, with `gh auth status` naming the
repositories' owner.

1. Create the new key in the OpenCode console. Keep the old one until step 5.
2. Save it. Run the first block alone: it waits for the paste and shows nothing. Press Enter after
   pasting, then run the second.

```sh
read -rs K
```

```sh
printf %s "$K" | gcloud secrets versions add opencode-api-key --project=forge-wingman --data-file=-
unset K
```

3. Check that OpenCode accepts it. This prints a status, never the key: `200` is accepted, `401`
   means the paste was wrong, so repeat step 2.

```sh
printf 'header = "Authorization: Bearer %s"\n' "$(gcloud secrets versions access latest --secret=opencode-api-key --project=forge-wingman)" \
  | curl -s -K - -o /dev/null -w '%{http_code}\n' https://opencode.ai/inference/go/v1/models
```

4. Copy it to this repository and to every other listed one, by running this once per repository
   with `R` changed. The list shows names and dates; the date must be today's.

```sh
R=alvintoh/forge-wingman
gcloud secrets versions access latest --secret=opencode-api-key --project=forge-wingman | gh secret set OPENCODE_API_KEY --env wingman -R "$R"
gh secret list --env wingman -R "$R"
```

5. Delete the old key in the OpenCode console once no run that started before step 4 is left: a
   run may still hold the old value.

6. Destroy the older versions in Secret Manager, so it holds one key. The first command lists the
   versions; keep the highest number and run the second for each of the others. A destroyed version
   cannot be brought back.

```sh
gcloud secrets versions list opencode-api-key --project=forge-wingman
```

```sh
gcloud secrets versions destroy <number> --secret=opencode-api-key --project=forge-wingman
```

#### The App key

The App needs one private key. GitHub lets it hold several so that a new one can be put in place
before the old one goes, and no key expires; outside a replacement, a second one is left over.

1. On GitHub, open Settings, Developer settings, GitHub Apps, Edit beside the App, then
   Credentials, Key pairs. Generate a private key; the browser downloads a `.pem` file.
2. Save it, with the file's own path:

```sh
gcloud secrets versions add github-app-private-key --project=forge-wingman --data-file=<file>.pem
```

3. Copy it to every listed repository, `R` changed each time:

```sh
R=alvintoh/forge-wingman
gcloud secrets versions access latest --secret=github-app-private-key --project=forge-wingman | gh secret set WINGMAN_APP_PRIVATE_KEY --env wingman -R "$R"
```

4. Print the fingerprint of the key in use. Key pairs shows the same value beside the key to
   keep. A fingerprint is not a secret.

```sh
gcloud secrets versions access latest --secret=github-app-private-key --project=forge-wingman | openssl rsa -pubout -outform DER 2>/dev/null | openssl dgst -sha256 -binary | base64
```

5. Once no run that started before step 3 is left, delete every other key under Key pairs,
   the downloaded files, and the older versions in Secret Manager as in step 6 above.

### Moving the keys (once, by the owner)

Only the repository's owner can configure an environment, so check `gh auth status` names that
account first.

The order is: environment, rule, keys, merge, wait, App permission, cache, delete. Until the
repository secrets are deleted a job falls back to the one of the same name, so stopping
after any earlier step breaks nothing. Merging before the environment exists also works: GitHub creates it, empty and open
to every branch, on the first job that names it, and step 1 then closes it (between step 1's
first two commands no branch is admitted, so paste them together). Only deleting a
repository secret early breaks a run.

1. Create the environment, then limit it to `main`. The read-back must print `main branch`
   and nothing else.

```sh
R=alvintoh/forge-wingman
gh api -X PUT "repos/$R/environments/wingman" --input - <<< '{"deployment_branch_policy":{"protected_branches":false,"custom_branch_policies":true}}'
gh api -X POST "repos/$R/environments/wingman/deployment-branch-policies" -f name=main -f type=branch
gh api "repos/$R/environments/wingman/deployment-branch-policies" --jq '.branch_policies[] | "\(.name) \(.type)"'
```

2. Check both Secret Manager values are readable. This prints their lengths, never the
   values; a `0` or an error means stop.

```sh
for s in github-app-private-key opencode-api-key; do
  gcloud secrets versions access latest --secret="$s" --project=forge-wingman | wc -c
done
```

3. Set the keys. The first two are copied without being shown. The third prompts: paste the
   Gemini key from Google AI Studio (create a new one there if the old is not kept).

```sh
R=alvintoh/forge-wingman
gcloud secrets versions access latest --secret=github-app-private-key --project=forge-wingman | gh secret set WINGMAN_APP_PRIVATE_KEY --env wingman -R "$R"
gcloud secrets versions access latest --secret=opencode-api-key --project=forge-wingman | gh secret set OPENCODE_API_KEY --env wingman -R "$R"
gh secret set GEMINI_API_KEY --env wingman -R "$R"
gh secret list --env wingman -R "$R"
```

4. Merge the change that names the environment.
5. Check the copied keys on `main`, where the environment's value wins over the repository's.
   `review-smoke` spends one model call and proves the OpenCode key. The next run's `pr` job
   proves the App key at its step "Mint the App's installation token".

```sh
R=alvintoh/forge-wingman
gh workflow run review-smoke.yml --ref main -R "$R"
```

6. Wait until no run that started before the merge is left. A run keeps the workflow files it
   started with: those read the repository secrets, restore the shared Bun cache, and ask the
   App for Workflows. This prints nothing once it is safe; put the merge time in first.

```sh
R=alvintoh/forge-wingman
MERGED=2026-01-01T00:00:00Z
gh run list -R "$R" --limit 200 --json databaseId,workflowName,status,createdAt \
  --jq ".[] | select(.status != \"completed\" and .createdAt < \"$MERGED\") | \"\(.databaseId) \(.workflowName) \(.status)\""
```

7. Take the Workflows permission from the App ([why](#pull-requests-and-auto-merge)). On
   GitHub: your profile picture, Settings, Developer settings, GitHub Apps, Edit beside the
   runner's App, Permissions & events, Repository permissions. Set Workflows to No access and
   click Save changes. It takes effect at once. While there, check that Administration,
   Environments and Secrets are No access too.

   Then check that no open `wingman/` branch changes `.github/workflows/`, and close and delete
   any that does: a branch pushed while the App held the permission keeps its workflow. This
   lists them, and must print nothing. `git push origin --delete <branch>` deletes one and
   closes its PR.

```sh
git fetch --prune origin
for b in $(git for-each-ref --format='%(refname:lstrip=3)' refs/remotes/origin/wingman/); do
  git diff --quiet "origin/main...origin/$b" -- .github/workflows || echo "$b"
done
```

8. Delete the Bun cache. A run's `check` job executes the build's code under `main`, so it can
   write a cache every later run on `main` restores. No job holding a key restores one any
   more; this removes what is already there. The list after it must print nothing.

```sh
R=alvintoh/forge-wingman
gh cache list -R "$R" --key bun- --limit 100 --json id --jq '.[].id' | xargs -n1 gh cache delete -R "$R"
gh cache list -R "$R" --key bun-
```

9. Delete the repository secrets. The list after it must print none of them.

```sh
R=alvintoh/forge-wingman
for k in WINGMAN_APP_PRIVATE_KEY OPENCODE_API_KEY GEMINI_API_KEY COMMANDCODE_API_KEY LLM_STATS_API_KEY; do
  gh secret delete "$k" -R "$R"
done
gh secret list -R "$R"
```

10. These live checks are left, since only now is no repository secret behind the keys. Do not
    re-run a run from before the merge: start a new one. The last two cannot be started by
    hand, so check each when it next occurs.

| Check | What proves it |
|---|---|
| One full run, through `model` and `pr` | `model` is the first job to take a key through a called workflow; an empty key stops it as `credential-absent`. `pr` mints the App token and opens the PR |
| One `pr-review` | the review posts, and a clean one requests auto-merge |
| One `automerge-withdraw` (a push by you to a run's PR) | its App token step is green; the job itself passes without it |
| One `plans-refresh` | the log has no `plansRefreshSourceUnread` line for the Gemini model list |
| A fix round, when one next occurs | `round` takes a model key, and `push` mints the App token and pushes its commit |
| A rebase repair, when one next occurs | `repair` takes a model key and reports an outcome |

```sh
R=alvintoh/forge-wingman
gh workflow run plans-refresh.yml --ref main -R "$R"
```

11. Prove a branch is refused. The run must fail with no step run and an annotation saying the
    branch is not allowed to deploy to `wingman`. A dispatched run takes a few seconds to
    appear, so run the last line again if it lists nothing.

```sh
R=alvintoh/forge-wingman
git fetch origin main && git push origin origin/main:refs/heads/keys-check
gh workflow run plan-smoke.yml --ref keys-check -R "$R"
gh run list --workflow plan-smoke.yml --branch keys-check --limit 1 -R "$R"
```

Once it has failed, remove the branch:

```sh
git push origin --delete keys-check
```

### Undoing it

If a key is wrong, set the repository secrets again. The jobs then work with or without the
environment's copies:

```sh
R=alvintoh/forge-wingman
gcloud secrets versions access latest --secret=github-app-private-key --project=forge-wingman | gh secret set WINGMAN_APP_PRIVATE_KEY -R "$R"
gcloud secrets versions access latest --secret=opencode-api-key --project=forge-wingman | gh secret set OPENCODE_API_KEY -R "$R"
gh secret set GEMINI_API_KEY -R "$R"
```

A bad value in the environment still wins over those, so delete it there too. This deletes the
OpenCode key's; change the name if another key is the wrong one:

```sh
R=alvintoh/forge-wingman
gh secret delete OPENCODE_API_KEY --env wingman -R "$R"
```

If the branch rule is wrong and `main` itself is refused, remove the rule. This opens the
environment, and the keys in it, to a workflow on every branch until step 1 is repeated, so
repeat it at once. Its second command may then answer that the rule already exists; the
read-back is what counts.

```sh
R=alvintoh/forge-wingman
gh api -X PUT "repos/$R/environments/wingman" --input - <<< '{"deployment_branch_policy":null}'
```

Do not delete the environment while a workflow on `main` names it: the next job would create it
again with no branch rule. To rotate a key, set it with `--env wingman`, and add the
same value to its Secret Manager secret, which the dispatcher reads.

## Pull requests and auto-merge

run.yml's pr job opens the PR with the run's GitHub App installation token
(`WINGMAN_APP_CLIENT_ID` variable, `WINGMAN_APP_PRIVATE_KEY` secret), set by hand.
The App may hold the Workflows permission only while the Actions policy and the required `owner-paths`
check below are both in force. Without them, a build could push a branch whose own
workflow reports `go` and `web` as passed, so the branch merges itself, and a workflow on `main`
reads the keys; the `wingman` environment ([Workflow keys](#workflow-keys)) cannot stop that.
Unless the checks file's `held_workflows` allows the edit, a run puts its edits under
`.github/workflows/` back before its checks and names them on the PR, or stops as `workflow-change`
when it changed nothing else, so a ticket with such an edit is the owner's to build. Should an edit
still reach the push without that permission, GitHub refuses it, and the run stops as
`workflow-push-refused` with GitHub's line as the detail. Each step asks the App only for the
permissions it uses.

One step asks for Workflows: the second token of `run.yml`'s `pr` job. It runs only when `main`'s
checks file lists `held_workflows` and every workflow edit on the branch is one that list allows
([README](../README.md)). So a repository without the list needs no such permission. With the list and
no permission, that step mints nothing and the run stops as `workflow-push-refused` before its push.

The dispatcher reads what the App holds and asks for all of it except Workflows, so its token never
carries that one.

The App must not hold Administration, Environments or Secrets either: Administration can lift
the environment's branch rule, and the other two can replace or delete a key.

A branch that edits no workflow can still be refused: GitHub compares a new branch with
`main`, so one built before `main` changed a workflow counts as changing it back. The `pr` job
therefore rebases onto `main` before its push. The dispatcher's branch update merges `main` into an open PR's branch, and
whether GitHub allows that when `main` brings a workflow change is not known. If it does not,
the dispatcher logs `pullUpdateRefused` and the PR stays behind; the owner updates it with
`gh pr update-branch <number>`. A fix round pushes one commit that changes no workflow file onto the
head the PR already has, with a token that does not ask for Workflows. On a branch that carries a
workflow edit, whether GitHub allows that is not known either; if it does not, the round pushes
nothing and is named `workflow-push-refused`. A repair of a conflicting pull request (`run.yml`'s
`repair-push` job) asks for no Workflows either, and never starts on a branch that changes a file
under `.github/`.

`main` is held by the `protect-main` ruleset: the `go`, `web` and
`owner-paths` checks must pass, and no approval is required. An auto-merge
request waits on those checks; the runner only requests it and can change none of them.
Every repository's rule must also require branches to be up to date before merging: a file
`main` moved into `.github/` after the review would otherwise not be seen as one there.

**A change under `.github/` waits for the owner twice over.** The runner never requests its merge,
and `owner-paths.yml` is GitHub's own check of the same thing. It passes at once when a PR changes
nothing there: `.github` is the same at the PR's commit and where its branch left `main`. Otherwise
it passes only when the owner approved the PR's newest commit. GitHub lets nobody approve their own
PR, so the owner's own passes when the owner opened or reopened it, or pushed on top of a commit
this check had passed. It fails when it cannot read all it needs, and on a PR into any branch but
`main`. A change of base starts no run: it cannot make a green answer wrong, and a red one is re-run.

To merge a PR that it holds:

1. Check that its base is `main`: an approval given before the base changed was given on another
   diff, and it still counts. If the PR is behind `main`, update its branch before you approve, since
   an approval counts only for the commit it was given on.
2. On the PR's Files changed tab, choose Review changes, Approve, Submit review.
3. Open the red `owner-paths` check, press Re-run jobs, then Re-run failed jobs. GitHub runs it
   again for the same commit, up to 30 days after its first run; after that, update the branch, then
   approve and re-run the new commit's check.
4. Merge once it is green. The surface's **MERGE PR** refuses while any check is red.

On the owner's own PR, a bot's push turns the check red, and it stays red when the owner pushes on
top or updates the branch. Read every commit, close the PR and reopen it, then check that its newest
commit is still the one you read. The old red check stays on that commit and the surface's
**MERGE PR** refuses while any check is red, so once the reopened check is green, update the branch
or push an empty commit. What the owner pulls and pushes counts as read, a bot's commit included.

A private repository that calls this workflow does so from its own `owner-paths.yml`, in a job that
grants `actions: read`, `contents: read` and `pull-requests: read`.

"Require review from Code Owners" is on in the same ruleset, and `.github/CODEOWNERS` names the owner
for everything under `.github/`. It only makes GitHub ask for the review: `main` requires no
approval, so it holds no merge (measured 2026-12-30). Requiring one approval would hold every PR.

**Two Actions policies keep a branch's own workflow from starting** (Settings, Actions, Policies).
GitHub applies both, so a workflow starts only on an event each of them allows:

| Policy | Covers | Allows |
|---|---|---|
| 19596, Allow this repo's event triggers | every workflow | `pull_request`, `pull_request_target`, `push`, `schedule`, `workflow_dispatch` |
| 45318, Only the hand-built workflows start from a push or a pull request | every workflow but the four in `held_workflows` (`.wingman/checks.json`) | `pull_request_target`, `schedule`, `workflow_dispatch` |

A new workflow on a branch is therefore refused on `push`, `pull_request` and `create`: each start ends
as a startup failure with no job. A file that must start on one of those joins both lists, the policy's
and `held_workflows`, in one change. *(Measured 2027-01-01 on PR 627: refused on all three, and the same
file ran on `push` and `pull_request` while the policy exempted it.)*

**`owner-paths` is required** in `protect-main`, since 2027-01-01. A required check that never reports
holds every PR, so add one only once it is on `main` and has been seen both red and green. *(Measured on
PR 627: red after a push on top of a commit it had not passed, green after a close and reopen.)*

If either is ever switched off, take the App's Workflows permission away first.

To require it again, open Settings, Rules, Rulesets, `protect-main`, Require status checks to pass,
Add checks. Type `owner-paths`, choose GitHub Actions as its source, set the same source for `go` and `web`, and
save. A PR opened before the workflow was on `main` has no such check, and shows it as expected
until its branch is updated, which the ruleset asks for anyway. Read the rule back. It must list
`go`, `web` and `owner-paths`, each with `"integration_id": 15368`, which is GitHub Actions; a line
without one accepts that name from any App:

```sh
gh api repos/alvintoh/forge-wingman/rules/branches/main \
  --jq '.[] | select(.type == "required_status_checks") | .parameters.required_status_checks'
```

To undo it, remove `owner-paths` from the same list.

The check alone does not stop a branch that sets out to forge it: a job in a workflow the branch adds
can also be named `owner-paths`, and how GitHub settles two checks of one name from two workflows is
not documented. Policy 45318 keeps such a workflow from starting on a push or a pull request. It
allows `workflow_dispatch`, which runs the branch's own copy, so never start a workflow on a branch
whose diff you have not read.

Auto-merge is off for a repository until all three are set:

| Setting | Value |
|---|---|
| Repository "Allow auto-merge" (`allow_auto_merge`) | on |
| The owner's switch (`runner auto-merge -mode on`) | on, stored at `settings/auto-merge`; no document counts as on, one that cannot be read as off |
| The repository's choice (`runner auto-merge -repo <owner/name> -mode on`) | on, stored in `settings/auto-merge`; a repository never saved counts as off |

The switch and each repository's choice decide auto-merge: it is on for a PR exactly while
the switch is on, that repository's choice is on and no escaped PR holds it, and a settings
read that fails holds it off. Turning the switch off turns every repository off at once, and
turning it on changes no repository whose choice is off or unsaved; `runner auto-merge`
alone prints the switch, every saved auto-merge choice and every saved front-end choice. The trailing rewrite rate is a guideline
beside it, shown
against a fixed 20% and holding nothing. It is taken over the thirty newest merged runner PRs,
whoever merged them: a PR that merged itself counts with its owner lines, usually 0, and so
does a row measured before the merge account was kept. The Autonomy page, the inbox's wait
reasons and the PR body name the rate against the guideline, or which condition stopped it
being computed. An auto-merged PR a later merge reverted, or named as fixed (`fixes #<n>`),
within 7 days of its merge holds auto-merge off until the owner switches it on again
(`adr/0018`).

The rate is measured rather than trusted. Each poll reads the run PRs whose merges landed
since the last one and writes onto each run row the lines the agent wrote, the lines the
owner changed after it, and the account GitHub resolved the merge to (`merged_by`): a commit
authored as the runner (`github-actions[bot]`) counts as the agent's, every other commit as
the owner's, and a merge whose account is a bot's merged itself.

The `dispatch/autonomy` document and its history, and the `runner autonomy` and `runner cd`
commands, were removed (`adr/0018`); eligibility now follows the settings above. Nothing reads
those documents or that field — they are left where they are, so a run row that carries an
old `autonomy` field is read exactly as one that does not.

With the switch and the repository's choice on, a run's PR of any size that fails no check gate
and is not a front-end change waiting for the owner gets the `wingman:auto-merge-eligible` label,
which must exist in the repository. Neither the
size nor the review sample takes part any more (updated 2026-12-01). A size-M or L run
with no recorded plan is never
labelled, and its PR body says so; a size-S run is labelled without one.
This repository's `.wingman/checks.json` protects every `infra/*.tf` file,
`infra/apply-image.sh` and `infra/settings.auto.tfvars`, plus the code that decides what
may merge, so a change to any of them waits for the owner; `infra/README.md` is not protected.
A change to any file under `.github/` waits too, in every repository and with no entry in that file.
A front-end PR while its project's Front-end changes choice is off, and a run whose
pre-open loop ended with a gate still failing after its fix
rounds, get the `wingman:needs-owner` label on the PR when it opens, which must exist in the
repository; it is a mark for the owner and takes no part in the auto-merge decision. A finding graded high
is `pr-review-post`'s to label, never the open step's, so the two never race. Findings left
unfixed by the pre-open review get no label, and the PR opens ready, not a draft, when those
findings are all that is open (updated 2026-12-03).
`pr-review.yml` reviews every ready PR against its Linear ticket and, when the PR carries that
label and its head is still the commit it reviewed, requests a squash auto-merge
pinned to that commit, and only on a run's `wingman/` branch, unless the review grades a finding
high: then `pr-review-post` adds `wingman:needs-owner` and the post job withdraws a request
already made (updated 2026-12-03). Settings that hold auto-merge withdraw one too, on a PR that
carries the eligible label (updated 2026-12-23). `pr-review-post` first reads
`settings/auto-merge` again and declines the request while the switch is off, the
repository's choice is off or was never saved, a front-end change's project choice is off,
an escaped PR holds it, or the document cannot be read, so its job needs the pr-review identity's credentials, the
`GOOGLE_CLOUD_PROJECT` variable and read access to that document; without them it never requests a merge. A push to that branch
removes the label and withdraws any request (`automerge-withdraw.yml`).

For a PR with that label, `pr-review-post` also reads `main` through GitHub at that moment, and
holds the merge, withdrawing a request already made, when any of these is true:

- `main`'s rules do not require every check `merge_checks` names in `main`'s
  `.wingman/checks.json`, or `go` and `web` when the file is absent or names none.
- The PR changes a path that file protects, any file under `.github/` (even where the checks file
  is absent or cannot be read), or the checks file itself, on either side of a rename. It then
  also gets `wingman:needs-owner`, which later reviews of the same change leave on.
- The file, the rules or the PR's list of files cannot be read in full, or the file is invalid.

The review comment names each cause. The reads use the job's own token, whose `contents: read` a
private repository needs. The workflow's own step looks at `main`'s rules once more, for the same
checks, before it requests the merge.

A front-end change is held for the owner, still as a ready PR, while its project's
**Front-end changes** choice is off or cannot be read. A change is front-end when a ticket
is labelled `area:fe` in Linear, a PR changes a file under a path prefix the
`WINGMAN_FRONT_END_PATHS` variable declares for its repository (a JSON object such as
`{"alvintoh/forge-wingman":["web/"]}`), or a changed file ends in `.css`, `.html`, `.jsx`,
`.scss`, `.svelte`, `.templ`, `.tsx` or `.vue`. A path setting that is not valid JSON makes
every PR a front-end change, and an unset one names no paths. `run.yml` reads the variable when
the PR opens and `pr-review.yml` again for the files at the reviewed head. While the project's
choice is on, a front-end change merges like any other PR. Switching the choice off, like
switching auto-merge off, does not by itself withdraw a merge already requested: the PR's next
review does.
The choice lives in `settings/auto-merge` beside each repository's auto-merge choice, and
one never saved is off, as for a newly listed project; listing a project again forgets the
choice saved before. The surface's first start with this setting stores a choice for every
project listed before 2026-12-29 (UTC): off for this repository, on for the others. It logs
`frontEndChoicesNotSeeded` when it cannot, and tries again at its next start.
The PR body names what matched.

A run whose branch changes `web/` also screenshots it: run.yml's `shots` job builds `web/dist`
and runs `tools/shots`, which writes `<width>/<route>.png` (widths s, m, l, xl), and the `pr`
job pushes those under `pr-<n>/` of the `evidence` branch and shows them in the PR body as a
table. `evidence-cleanup.yml` removes that folder when the PR closes. A capture that fails
leaves the run and the PR as they would be without it.

The build agent runs in the agent container and the pre-PR checks in the checks image,
so it has no shell on the runner to forge a job output: `build` and `plan-stage` refuse to
start without `WINGMAN_AGENT_IMAGE`, and `build` without its checks image. The review's
verdict comes from its own job, and pr-meta derives the write set from the branch's bundle and measures it against the plan in the run record.
The summary's `ready` flag, which decides whether a PR is a draft when the pre-PR loop
left something open, is still the model's verdict, so the agent's diff can steer it: it is
advisory, not trusted. The gates that cover it are the plan's write set, the check gates,
the required `go` and `web` checks and the pr-review verdict.

The review itself is not proof against the build agent either: the agent writes the
diff the reviewer reads, so it can plant instructions that steer one model to a clean
review. The required checks, the review sample and independent specialist reviews
narrow that; none closes it.

## Pull request review

`pr-review.yml` runs on `pull_request_target` as the file is on `main`, for a
non-draft PR from this repository into `main`, and never checks out or runs the
PR's code. Its `context` job runs as `wingman-pr-review`, mints a read-scoped
token on a second Linear app to read the ticket the PR's title or body names, and
reads the diff through the API; its `review` job holds only the model key; its `post` job comments,
sets the `wingman-review` status on the reviewed commit and makes the merge
request with the App token. A PR naming no ticket gets an `error` status saying why
and no review. The status is not a required check, so a PR is never blocked by it.

The second app exists because one app's tokens must all share one scope: a
client-credentials mint with a different scope revokes every token the app holds,
so a read token minted on the dispatcher's app would revoke the dispatcher's and
the webhook's. To set it up:

1. In Linear, create an OAuth application with client credentials enabled and the
   `read` scope only.
2. Add its client id and secret as the first versions of `linear-review-client-id`
   and `linear-review-client-secret`, by hand, after `tofu apply` creates them.
3. Authorize it once with `actor=app`, so Linear creates its app user and adds it to
   the team: give the app a callback URL (any, such as `http://localhost:8765/callback`),
   open `https://linear.app/oauth/authorize?client_id=<linear-review-client-id>&redirect_uri=<that URL, encoded>&response_type=code&scope=read&actor=app`
   and approve. No code exchange is needed.

If the review's `context` job fails with `the Linear API refused the query: Entity not
found: Issue`, the app's user has lost the team: a workspace admin suspended it (Linear
records `adminSuspended`). Linear refuses to unsuspend an app user ("Users tied to an
OAuth client cannot be directly unsuspended"), so repeat step 3, which reactivates it
and restores its team membership. Revoking its client-credentials tokens does not
suspend it (tested 2026-10-22). Do not suspend `Forge Wingman` or `Forge Wingman Review`
in Linear's Members.

## Plans refresh

`plans-refresh.yml` runs `runner plans-refresh` every Monday at 03:17 UTC and on
`workflow_dispatch`: it writes one dated facts document per configured plan and changes nothing
else. It runs as `wingman-plans-refresh` (`identity.tf`), bound to that workflow file alone,
with `roles/datastore.user` carrying the runner's condition (only the `forge-wingman` database). It holds no
storage or Cloud Run grant; the job's one key is the `wingman` environment's `GEMINI_API_KEY`.

Firestore IAM scopes to databases, not collections, so the account holds the same write the
runner does on the `forge-wingman` database: plan records, settings and the auto-merge switch
included. That the refresh writes facts alone is enforced by the command's store interface
(`planFactsStore` in `cmd/runner/plans_refresh.go`), not by IAM. Like the runner, it cannot
reach any other database.

The job needs `GCP_WIF_PROVIDER`, `GCP_PLANS_REFRESH_SERVICE_ACCOUNT` and `WINGMAN_ACCOUNT`
(already set repository-wide: the owner commands refuse to open the store without it), and
fails at its first step naming the first two when one is empty. `WINGMAN_LEADERBOARD_URL` is
optional.

A plan whose model list was refused, or whose facts could not be read or written, makes the
command exit 1 once the other plans are done, so the run goes red and GitHub's failed-run
email is the notice. So does a source that has stayed unread for more than 21 days (a vendor
page, a model list, the published model limits or the leaderboard): the error names the plan
and the source, or the shared source once, and a source never read well is aged from the first run that found it unreadable.
A plan with no API base to read a model list from is recorded as not applicable and is never
aged, since that is how the plan is configured and not an outage. Until then an unreadable
source or settled-run read only logs
`plansRefreshSourceUnread` or `planRankingUnread` and the run stays green, so one vendor's
outage does not fail the job; the run shows each such line as a warning annotation.

Roll it out in this order:

1. Apply the identity alone. The plan names the service account and its two bindings and
   changes nothing existing; the placeholders satisfy variables these targets do not use.

```sh
cd infra
V=(-var=dispatcher_image=x -var=webhook_image=x -var=linear_delegate=x -var=surface_image=x -var=surface_owner_email=x)
T=(-target=google_service_account.plans_refresh -target=google_service_account_iam_member.plans_refresh_wif -target=google_project_iam_member.plans_refresh_datastore)
# expect: Plan: 3 to add, 0 to change, 0 to destroy.
tofu plan "${T[@]}" "${V[@]}" -out="$TMPDIR/plans-refresh.tfplan"
tofu apply "$TMPDIR/plans-refresh.tfplan"
```

2. Add `plans_refresh_service_account` to the `for` loop of the probe in
   [Owner database, Read it back](#read-it-back). Expect `forge-wingman: w=200 r=200` and `403` on the others,
   then delete the `probe/check` documents.
3. Set `GCP_PLANS_REFRESH_SERVICE_ACCOUNT` from `plans_refresh_service_account`.
4. Push `.github/workflows/plans-refresh.yml` by hand and merge.
5. Count the configured plans. With none, the run is green, logs `plansRefreshNothingToRead` and
   writes no document, so define one with `plan-define` first ([List a project](#list-a-project)
   shows the environment the owner commands need).

```sh
GOOGLE_CLOUD_PROJECT=forge-wingman WINGMAN_ACCOUNT=alvintoh GITHUB_REPOSITORY_OWNER=alvintoh \
  go run ./cmd/runner plan-list
```

6. Dispatch it on `main`, then read the facts back:

```sh
gh workflow run plans-refresh.yml --ref main
gh run watch "$(gh run list --workflow plans-refresh.yml --limit 1 --json databaseId --jq '.[0].databaseId')" --exit-status
```

The run's log must show one `planFactsWritten` line per configured plan, each with today's
`read_on`, and a document under each plan's `facts` collection dated that day. A refused list
shows `planModelListRefused` and `runnerFailed` and a red run.

## Rolling out the publisher

1. Merge.
2. `tofu plan`, then `tofu apply`. The plan only adds: the `rule-stack` provider,
   the publisher, its binding and its two bucket grants. Read back the provider's
   condition and the projections bucket's IAM policy.
3. Set the rule stack's two variables above.
4. Pin the publish workflow's checkout of this repository to the merge commit
   from step 1.
5. Merge the rule stack's publish workflow; that push is the first publish.
   `projections/current` must name the merged sha.
6. Dispatch the publish workflow on `main` a second time: it must be green, and
   its upload lines must read 412. If they read 403, the uploads could count 403
   as done for the sha objects, since only this identity's create path produces
   it there.
7. Dispatch the publish workflow from a branch other than `main`: its auth step
   must be refused.

## Dispatcher

`dispatcher.tf` is the poller: a Cloud Run job that Cloud Scheduler wakes on eight
ticks an hour (minutes 0, 10, 15, 20, 30, 40, 45 and 50), and the dispatcher polls
every 15 minutes unless the owner saved 10 on the Configuration page; the webhook
starts a poll at once. One execution is one poll — admit every ticket Linear has
delegated, then walk the queue in priority order and start every run admission
lets start: the discovered concurrency limit, the platform cap, the owner's
runs-per-repo cap (default 5, kept in the owner database), the large-run cap,
blocking relations and the open-PR review limit each withhold a run until a later
poll. A run the plan's own allowance window or model cap would withhold starts
on the plan's free models instead, a private repository's only after
`runner plan-optin -private`. A dispatch GitHub refuses releases its claim, so the
next poll takes it again. A poll admits only the tickets the owner has delegated
to the agent; it never delegates one itself.

A systemic stop — a missing key, an identity mismatch, an exhausted allowance —
trips the breaker, and every poll admits nothing until `runner reset-breaker`
clears it. Each poll also posts the waiting systemic-failure notices to Slack
(`notice.tf` grants the read), class and link only.

A run whose model prices peak-hour rates waits for the window to pass, unless the
owner switches it off: `runner peak-mode` prints the mode and `runner peak-mode -mode always`
lets runs start at any hour (`-mode off-peak-only` restores the default), read by the
next poll with no redeploy. The surface's Configuration page lists the same windows
and carries the same switch (Avoid peak hours).

Two identities, and no grant in common: the job reads the store, and the
schedule can only start the job.

| Service account | Grants |
|---|---|
| `dispatcher` | Firestore read/write on the queue, read `github-token`, `opencode-api-key` and `notice-webhook-url` |
| `dispatcher-schedule` | start one execution of the `forge-wingman-dispatcher` job |

Three variables name what OpenTofu cannot guess, and a fourth is optional:

| Variable | What it is |
|---|---|
| `dispatcher_image` | the image to run. `deploy-dispatcher.yml` pushes it on merge with `CMD=dispatcher` and names the digest ([Deploy](#deploy)); by hand, push it yourself and name the digest |
| `webhook_image` | the webhook service's image, built with `CMD=webhook`; pushed and named by digest the same way |
| `linear_delegate` | the Linear id of the agent the job acts for; a poll whose token is another agent's admits nothing |
| `dispatcher_settings` | optional. A map of `WINGMAN_PLATFORM_CAP`, `WINGMAN_LARGE_CAP`, `WINGMAN_REVIEW_WIP`, `WINGMAN_STABLE_RUNS`, `WINGMAN_RISE_WITHIN`, `WINGMAN_HALVE_BEYOND`, `WINGMAN_TWO_STAGE` and `WINGMAN_DECISION_TIMEOUT` to a value; a key left out keeps its default. `WINGMAN_DECISION_TIMEOUT` is how long a run waits on an owner decision (e.g. `24h`) before it is stopped as waiting-on-owner. Both the dispatcher job and the surface service read it: the job runs under these settings and the surface's configuration view shows them, so a change needs both applied. The live values are in `settings.auto.tfvars`, which every plan and apply reads, so change them there. `WINGMAN_REVIEW_WIP` is the value admission holds until the owner saves a Review WIP in the owner database |

### Changing a setting

Where each dispatcher setting lives decides how it changes:

| Setting | Changed in | Takes effect |
|---|---|---|
| `WINGMAN_TWO_STAGE`, `WINGMAN_DECISION_TIMEOUT` and the other `dispatcher_settings` keys | `settings.auto.tfvars`, in a pull request | after the two applies below |
| the Review WIP limit | the owner database: the surface's Configuration page, or `POST /api/review-wip`, writing `settings/review-wip` (the `WINGMAN_REVIEW_WIP` value stands until one is saved) | the next poll, no deploy |
| the repository allowlist (once `WINGMAN_REPOS`, then the `linear_repositories` variable) | the owner database: the surface's Projects card, or `runner project-add` / `project-remove` ([Owner database](#owner-database)) | the next poll, no deploy |
| the runs-per-repo cap | the owner database: `POST /api/runs-per-repo` writes `settings/runs-per-repo` (no Configuration-page control yet) | the next poll, no deploy |
| peak-hour mode | `runner peak-mode`, or the surface's Avoid peak hours switch | the next poll, no deploy |

A `settings.auto.tfvars` change is applied by hand once merged, the job and the surface each
alone. Neither `deploy-surface.yml` nor `deploy-dispatcher.yml` runs for an `infra/` change,
and each refuses a plan that changes more than the image, so neither carries a setting. Pass
each deployable's live image so neither is redeployed:

```sh
cd infra
D=$(gcloud run jobs describe forge-wingman-dispatcher --region=us-central1 --project=forge-wingman \
  --format='value(spec.template.spec.template.spec.containers[0].image)')
L=$(gcloud run jobs describe forge-wingman-dispatcher --region=us-central1 --project=forge-wingman \
  --format=json | jq -r '.spec.template.spec.template.spec.containers[0].env[] | select(.name=="LINEAR_DELEGATE") | .value')
S=$(gcloud run services describe forge-wingman-surface --region=us-central1 --project=forge-wingman \
  --format='value(spec.template.spec.containers[0].image)')
V=(-var="dispatcher_image=${D}" -var="linear_delegate=${L}" -var="surface_image=${S}"
   -var=webhook_image=x -var=surface_owner_email=<owner google account>)
# expect: Plan: 0 to add, 1 to change, 0 to destroy, and only the env lines you edited differ.
tofu plan -target=google_cloud_run_v2_job.dispatcher "${V[@]}"
tofu apply -target=google_cloud_run_v2_job.dispatcher "${V[@]}"
tofu plan -target=google_cloud_run_v2_service.surface "${V[@]}"
tofu apply -target=google_cloud_run_v2_service.surface "${V[@]}"
```

With nothing edited, the job's plan reads `No changes.` (checked 2026-11-03 against the live job):
the settings above are the ones it runs under, and the `client` stamps gcloud leaves on a
hand-run update are ignored.

### The queue tie-break

Runs of one priority are claimed oldest-queued first, by a `queued_at` field the
dispatcher stamps whenever it queues or requeues a run. `queue_claim_by_queued_at`
serves that read, and `Candidates` fails every poll until the index is READY, so a
fresh project applies the index before it starts the dispatcher.

A queued or planned row without `queued_at` or without a priority is invisible to that
query. `Candidates` counts the queued and planned rows against those the query can
list and logs `queuedRowsNotListed` with both counts when they differ. To stamp
`queued_at` on the rows lacking it, run `runner backfill-queued-at -dry-run`, then `runner backfill-queued-at`, from a checkout
with `GOOGLE_CLOUD_PROJECT`, `WINGMAN_ACCOUNT` and `GITHUB_REPOSITORY_OWNER` set (the
last two must name the same owner) and credentials that can write the queue. It stamps
each from its `started_at`, else its `updated_at`, skips a row that changed since it was
listed, and reports `stamped` and `skipped` in `queuedAtBackfilled`; running it again
stamps nothing.

A priority edit in Linear reaches the queue only when the app's webhook also delivers
Issue updates.

### Secrets

The apply creates `github-token` with no value in it; the job reads the
secret's latest version as a run starts, so a rotation is the next run's
business and not a redeploy's.

```sh
printf %s "$GITHUB_TOKEN" | gcloud secrets versions add github-token --data-file=-
```

The apply also creates `opencode-api-key` with no value in it: admission reads
the OpenCode Go plan's live usage windows with that key before it starts a run
on the plan and judges its windows by them, so use outside the runner counts and
each window resets on the plan's own date. Set it to the same value as the
`wingman` environment's `OPENCODE_API_KEY`; unset, the read logs `goUsageNotRead`
and admission falls back to the plan's fixed limits. The account's **Use balance**
switch, on OpenCode's Go subscription page, is expected to be off: with it on,
use past a limit is charged to the account's balance instead of refused.

```sh
printf %s "$OPENCODE_API_KEY" | gcloud secrets versions add opencode-api-key --data-file=-
```

The GitHub token also needs these permissions on every listed repository.
`pull_requests: read`: admission counts the open PRs awaiting the owner's
review, and a repository it cannot read leaves that count unknown, which admits
only a lone run.
`actions: write`: the dispatch is a `workflow_dispatch`, which GitHub refuses
with 403 "Resource not accessible by personal access token" without it. The
same permission cancels a workflow run when the owner removes a running build
from the Running list; the surface records the request and needs no GitHub
access for it. The dispatcher adds `wingman:hold` to that ticket through the
Linear app, so its issue write permission covers the hold label. The label must
already exist in the workspace or on the ticket's team; without it no build is removed.
*Updated (2026-11-19):* **Contents: Read and write** and **Pull requests: Read and
write** (the second replaces `pull_requests: read` above): when an auto-merged PR
turns main red, the dispatcher opens its revert with GraphQL's `revertPullRequest`,
which pushes a revert branch (Contents) and opens a pull request from it (Pull
requests), and needs both. Without them GitHub refuses it, the dispatcher logs
`revertNotOpened reason=refused` and latches auto-merge off with no revert prepared.

The dispatcher's checks phase reads check runs, commit statuses and the branch rules of
each listed repository with no permission beyond those above, which works only on a public
repository; a private one is unsupported, since fine-grained tokens have no Checks permission.
The notice for a check that failed on a merge commit reads GraphQL's `statusCheckRollup`
instead, with the App's installation token. On a private repository that needs the App's
**Checks: Read-only** permission, accepted on the installation; it has not been tried on one yet.
A read GitHub refuses is logged as `mergeChecksUnread reason=refused` with GitHub's message, and
what it refused sends no notice. Data that arrived beside the refusal is still used, so another
pull request's failed check in the same reply is still told.

`secrets.tf` creates four more, empty and readable by no identity until the code
that reads each lands and grants its own (`notice.tf` grants the dispatcher
`notice-webhook-url`; `linear_app.tf` grants the dispatcher and the webhook the
two client credentials): `linear-client-id` and
`linear-client-secret` (the Forge Wingman Linear app, client credentials on),
`linear-webhook-secret` (Linear issues it once the webhook service has a URL;
the webhook reads it) and `notice-webhook-url` (the Forge Slack incoming
webhook). No Linear access token is stored: the dispatcher mints one per poll
and the webhook one per instance, from the first two, and both revoke what
they mint.

`linear_delegate` is that app's user id, `dbffe977-856f-4b88-a728-3cf2ca54fea6`;
every apply must pass it.

### A ticket

A delegated issue is queued only with a repo label and a size within the ceiling,
and is recorded as refused otherwise, in `rejected_tickets/<identifier>`:

| Label | Values | Without it |
|---|---|---|
| `size:` | `S`, `M`, `L` | sized from its title and criteria (`sized_by: deterministic`); `XL`, or signals above `L`, is refused `size-above-ceiling` |
| `repo:` | `owner/name`, listed in the owner database | refused `no-repository` or `repository-not-allowlisted` |

Delegating a ticket whose run has already ended does not queue it again; that needs
`runner requeue`.

A size label always wins over the sizer; nothing reads the issue's own estimate.

Rollout: apply with the three variables, add the two secret versions, delegate
one issue to the agent, then read the job's log for the poll that took it.

```sh
gcloud logging read 'resource.type="cloud_run_job"' --freshness=1h --limit=50
```

## Owner database

*Updated (2026-12-22):* the app's data now lives in one database, `forge-wingman`
(`docs/adr/0026-all-of-the-apps-data-lives-in-one-database.md`), and every datastore binding
allows only it; the text below describes the earlier two-database layout, kept until the
`(default)` and `owner` databases are retired.

`owner` is a second Firestore database holding the owner's controls: the repository
allowlist and each project's phase state (`docs/adr/0019-owner-controls-live-in-an-owner-database.md`).
It exists so the runner cannot change what it works on. The runner's
`roles/datastore.user` binding (`identity.tf`) carries a condition that excludes it, and so
does the webhook's (`webhook.tf`): the webhook is public and never reads the owner's controls.
The dispatcher and the surface keep their unconditional grants, which reach every database,
because the dispatcher reads `owner` and the surface writes it.

### Apply

Apply it targeted: a plain `tofu apply` needs every deployable's live image, or it redeploys
them with whatever it is given. `dispatcher_image`, `webhook_image` and `linear_delegate` have no default, and
neither target uses them, so a placeholder satisfies the plan and the apply; a target that
did depend on one would need its live value.

```sh
cd infra
# expect: Plan: 2 to add, 0 to change, 1 to destroy.
tofu plan -target=google_firestore_database.owner -target=google_project_iam_member.runner_datastore \
  -var=dispatcher_image=x -var=webhook_image=x -var=linear_delegate=x
tofu apply -target=google_firestore_database.owner -target=google_project_iam_member.runner_datastore \
  -var=dispatcher_image=x -var=webhook_image=x -var=linear_delegate=x
```

The plan reads that way because the runner's binding is replaced create-first, then the
unconditional one is destroyed: IAM grants add up, so destroying first would leave the
runner with no datastore access while a run starts. If an apply stops between the two, both
bindings stay, which is today's access; rerun it.

### List a project

Run from a terminal with `GOOGLE_CLOUD_PROJECT`, `WINGMAN_ACCOUNT` and
`GITHUB_REPOSITORY_OWNER` set (the last two name the same owner): the owner commands check
the account before they write.

```sh
GOOGLE_CLOUD_PROJECT=forge-wingman WINGMAN_ACCOUNT=alvintoh GITHUB_REPOSITORY_OWNER=alvintoh \
  go run ./cmd/runner project-add -linear-project forge-wingman -repo alvintoh/forge-wingman
```

`project-remove` takes `-repo` alone. The dispatcher reads the list once per poll, so an
addition is admitted by the next one.

### Read it back

A policy that reads right is not a policy that refuses, so check with a write and a read.
Each line prints the HTTP status of a document write (`w`) and read (`r`) made as that
identity; the document is removed after. Needs `roles/iam.serviceAccountTokenCreator` on the
three accounts.

```sh
P=forge-wingman
probe() {
  local tok url
  tok=$(gcloud auth print-access-token --impersonate-service-account="$1")
  url="https://firestore.googleapis.com/v1/projects/${P}/databases/${2}/documents/probe/check"
  printf 'w=%s r=%s' \
    "$(curl -s -o /dev/null -w '%{http_code}' -X PATCH -H "Authorization: Bearer $tok" \
      -H 'Content-Type: application/json' -d '{"fields":{"probe":{"booleanValue":true}}}' \
      "${url}?updateMask.fieldPaths=probe")" \
    "$(curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $tok" "${url}")"
}
for out in runner_service_account webhook_service_account dispatcher_service_account surface_service_account; do
  sa=$(tofu output -raw "$out")
  echo "$out forge-wingman: $(probe "$sa" forge-wingman)  owner: $(probe "$sa" owner)  default: $(probe "$sa" '(default)')"
done
```

Expect `w=200 r=200` on `forge-wingman` for all four, and `w=403 r=403` on `owner` and
`(default)` for all four. Then delete the probe document (`probe/check`) in `forge-wingman`
from the console or with the same token.
Also confirm the database exists: `gcloud firestore databases list --project=forge-wingman`.

If the runner gets `200` on `owner` or `(default)`, the condition does not bind: settle the expression, and whether `resource.type` must be
pinned, before relying on it.

IAM's attribute reference advises pinning `resource.type` beside `resource.name`. Its
Firestore value is not on that page, so the condition uses the name alone; the check
above is what shows it refuses.

## Prompt caching

Every phase of a run sends the same projection prefix to the model, so most of
what it reads is served from the provider's cache. Measured on three runs
(2026-10-14; their run ids were not recorded): 96-98% of a run's input
tokens are cache reads, but a phase's *first* request varies with how warm that prefix still is:

| Run | First request |
|---|---|
| build, started soon after another run on the same sha | 99% cached |
| build, overlapping another run | 64% cached |
| plan, started hours after the last run on that sha | 4% cached, 52k tokens fresh |

A review pass (FR-28) starts a fresh session, so its first request is always
cold: it reads the projection's rules and the diff, and the rules prefix is the
one the build request reads. The 10-16k tokens recorded here for a review's
first request were measured before the pass carried those rules. A phase's
first-request fresh and cached tokens and the cached share of its whole input are
written to the run record (`cache` in `runs/<identifier>`, from the build's
`Summary.Cache`), and the statistics endpoint prints a run's own share per run
(`runs` in `/api/comparison`).

**Why the plan stage runs cold: the gap between runs.** A cache stays warm only
while something reads it, and a plan stage is the phase that most often starts a
long time after the last thing that read the prefix — hours before its own build
in the two-stage dispatch, or hours after the last run of that sha — so its first
request finds the prefix gone. The record reports how cold a run was, not why. (A
run planned by the separate plan-stage dispatch carries no plan entry there: that
job reports no summary at all, its tokens included.)

**Retention is not documented by the provider** (checked 2026-10-14, on Command
Code, the runs' former plan; OpenCode Go's is unchecked). Command Code's docs
(`https://api.commandcode.ai/docs`, all 60 pages) carry cache prices and a ~98%
hit-rate claim, and one TTL — 15 minutes, on the CLI's own fetch-tool response
cache — but no prompt-cache window. DeepSeek's own cache page is not reachable
from the runner's egress allowlist (the plans' own API hosts alone), and the
repository's own measurement (2026-10-05: whole-context misses 0.2-1.8 min
apart, so not expiry) bounds nothing hours out.

**Batch delegations that share a prefix.** Delegate the tickets of one sha
together rather than one every few hours: each run's first request then reads the
cache the run before it left warm, and only the batch's first run pays the cold
prefix — the 52k fresh tokens in the table above. This is measured on runs of one
sha: two shas are two prefixes, and nothing here says they warm each other.

## Surface

`surface.tf` holds the identity the surface runs under — the Cloud Run service
that serves the SPA and the JSON views. Its views read the store, and it writes
the two settings an owner switches from a page: `settings/auto-merge` for the
auto-merge switch and each project's choice, and `settings/peak-mode` for the peak mode, which
`cmd/surface`'s own handlers write and nothing else.

**A Firestore grant is made at the project, and no role narrows one to a
document**, so that one-document scope is held by the code rather than by the
grant.

| Service account | Grants |
|---|---|
| `surface` | Firestore read/write; `secretAccessor` on `surface-merge-token`; `objectViewer` on `gs://<project>-completions`, objects under `progress/` and a listing of that prefix, to show a running build's progress; `run.invoker` on the `forge-wingman-dispatcher` job, to wake a poll ([Refresh wakes the dispatcher](#refresh-wakes-the-dispatcher)) |

### The service

`forge-wingman-surface` is a Cloud Run service behind Identity-Aware Proxy (IAP), turned on
at the service itself, so no load balancer stands in front. IAP signs the caller in with
Google before a request reaches the container; the container reads `PORT`,
`GOOGLE_CLOUD_PROJECT` and, for the merge route, `WINGMAN_MERGE_TOKEN` (below). Two grants make that work: the IAP service agent
(`service-<project number>@gcp-sa-iap.iam.gserviceaccount.com`) holds `roles/run.invoker`
on the service, and `surface_owner_email` holds `roles/iap.httpsResourceAccessor` on it.
Anyone else is refused at the proxy. `invoker_iam_disabled` stays unset.

The provider has no resource for the IAP service agent, and the grant above fails if the
agent does not exist yet. If the apply reports it missing, create it once with
`gcloud services identity create --service=iap.googleapis.com --project=forge-wingman`
and rerun the apply.

### The merge token

`surface-merge-token` holds the GitHub token the merge route acts with. The apply creates
it empty, grants `secretAccessor` on it to the `surface` service account alone, and passes its
latest version to the service as `WINGMAN_MERGE_TOKEN`. Without a value the route answers 503.

Create a fine-grained personal access token as the owner, limited to `alvintoh/forge-wingman`,
with these repository permissions and no others (Metadata read is added automatically). Read
against GitHub's fine-grained permissions page, 2026-10-22:

| Permission | Level | Used by |
|---|---|---|
| Contents | Read and write | `PUT /pulls/{n}/merge` |
| Pull requests | Read-only | `GET /pulls/{n}` |
| Commit statuses | Read-only | `GET /commits/{sha}/status` |

Fine-grained tokens have no Checks permission. The check-runs read needs none while the
repository is public; if it goes private, read the checks through the GraphQL
`statusCheckRollup` that `PullSummaries` already uses.

Cloud Run resolves `latest` when a revision starts, so the value must exist before the service
is applied: secret first, value second, service third:

```sh
cd infra
T=(-target=google_secret_manager_secret.surface_merge_token
   -target=google_secret_manager_secret_iam_member.surface_merge_token)
V=(-var=dispatcher_image=x -var=webhook_image=x -var=linear_delegate=x
   -var=surface_image=<the image digest now serving> -var=surface_owner_email=<owner google account>)
tofu apply "${T[@]}" "${V[@]}"
pbpaste | gcloud secrets versions add surface-merge-token --project=forge-wingman --data-file=-
pbcopy < /dev/null
tofu apply -target=google_cloud_run_v2_service.surface "${V[@]}"
```

Read it back: `gcloud secrets get-iam-policy surface-merge-token --project=forge-wingman` lists the
`surface` service account and nothing else, and `gcloud run services describe forge-wingman-surface`
shows `WINGMAN_MERGE_TOKEN` sourced from the secret. A new revision reads the value again, so
rotate by adding a version and applying the service once more.

### Refresh wakes the dispatcher

`POST /api/projects/recheck` wakes the dispatcher job while a listed project is not reachable
and no wake is pending, so the dispatcher reads the repository again with its own token; the
surface's merge token never reads reach (`adr/0024`). It records the wake on `settings/poll`
and calls the job's run endpoint, which the service reads from `DISPATCHER_RUN_URI` (the
`dispatcher_run_uri` local in `dispatcher.tf`). Without that variable the route answers 503
and nothing else changes. The call needs `dispatcher_surface_invoker`, `roles/run.invoker` for
the `surface` service account on the job, beside the runner's grant.

Apply it by hand **before the pull request that adds it merges**: the merge's
`deploy-surface.yml` refuses a plan that changes more than the image, so an unapplied
`DISPATCHER_RUN_URI` would stop the deploy. The grant is not in the service's `depends_on`,
since the deploy identity cannot read job IAM. The targets pull in the dispatcher job and the
service, so pass each one's live image and values, as in [Changing a setting](#changing-a-setting):

```sh
cd infra
D=$(gcloud run jobs describe forge-wingman-dispatcher --region=us-central1 --project=forge-wingman \
  --format='value(spec.template.spec.template.spec.containers[0].image)')
L=$(gcloud run jobs describe forge-wingman-dispatcher --region=us-central1 --project=forge-wingman \
  --format=json | jq -r '.spec.template.spec.template.spec.containers[0].env[] | select(.name=="LINEAR_DELEGATE") | .value')
S=$(gcloud run services describe forge-wingman-surface --region=us-central1 --project=forge-wingman \
  --format='value(spec.template.spec.containers[0].image)')
V=(-var="dispatcher_image=${D}" -var="linear_delegate=${L}" -var="surface_image=${S}"
   -var=webhook_image=x -var=surface_owner_email=<owner google account>)
T=(-target=google_cloud_run_v2_job_iam_member.dispatcher_surface_invoker -target=google_cloud_run_v2_service.surface)
# expect: Plan: 1 to add, 1 to change, 0 to destroy.
tofu plan "${T[@]}" "${V[@]}" -out="$TMPDIR/surface-recheck.tfplan"
tofu show -json "$TMPDIR/surface-recheck.tfplan" |
  jq '[.resource_changes[] | select(.change.actions != ["no-op"]) | {address, actions: .change.actions}]'
```

The list must read exactly `dispatcher_surface_invoker` with `["create"]` and
`google_cloud_run_v2_service.surface` with `["update"]`, and the plan's text must show the
service's one added `env` block, `DISPATCHER_RUN_URI`, and no other attribute changed: no
replace, no destroy, no change to the job. Anything else stops for the owner. Then apply the
saved plan, never a fresh one:

```sh
tofu apply "$TMPDIR/surface-recheck.tfplan"
```

Read it back. The job's policy lists `serviceAccount:surface@forge-wingman.iam.gserviceaccount.com`
under `roles/run.invoker` beside the runner and the schedule, and the service prints the job's
run endpoint:

```sh
gcloud run jobs get-iam-policy forge-wingman-dispatcher --region=us-central1 --project=forge-wingman
gcloud run services describe forge-wingman-surface --region=us-central1 --project=forge-wingman \
  --format=json | jq -r '.spec.template.spec.containers[0].env[] | select(.name=="DISPATCHER_RUN_URI") | .value'
```

### OAuth client and consent screen (once, by the owner)

The project has no organization, so IAP cannot use Google's managed client: it needs a custom
OAuth client and an External consent screen. Neither has a resource in this configuration, and
OAuth clients cannot be created programmatically. Steps from Google's guide to enabling IAP for
external applications (docs.cloud.google.com/iap/docs/custom-oauth-configuration, read
2026-10-20):

1. Console, Google Auth Platform, Branding: Get started. Enter an app name and a user support
   email, set Audience to External, enter a contact email, and Create. If the Audience page reads
   Testing, add `surface_owner_email` as a test user.
2. Console, APIs & Services, Credentials: Create credentials, OAuth client ID, application type
   Web application, with a name. Note the client ID.
3. In that client's Authorized redirect URIs, add
   `https://iap.googleapis.com/v1/oauth/clientIds/<CLIENT_ID>:handleRedirect` and Save.
4. Once the service exists, give IAP the client: a file with
   `accessSettings: {oauthSettings: {clientId: <id>, clientSecret: <secret>}}`, then
   `gcloud iap settings set <file> --project=forge-wingman --resource-type=cloud-run --region=us-central1 --service=forge-wingman-surface`.
   Delete the file afterwards: it holds the client secret.

### Apply

Apply it targeted, for the same reason as the owner database. `dispatcher_image`, `webhook_image` and
`linear_delegate` are not used by these targets, so a placeholder satisfies them;
`surface_image` and `surface_owner_email` are used and need their live values.

```sh
cd infra
T=(-target=google_project_service.this -target=google_cloud_run_v2_service.surface
   -target=google_cloud_run_v2_service_iam_member.surface_iap_invoker
   -target=google_iap_web_cloud_run_service_iam_member.surface_owner)
V=(-var=dispatcher_image=x -var=webhook_image=x -var=linear_delegate=x
   -var=surface_image=us-central1-docker.pkg.dev/forge-wingman/forge-wingman/surface@sha256:<digest>
   -var=surface_owner_email=<owner google account>)
tofu plan "${T[@]}" "${V[@]}"
tofu apply "${T[@]}" "${V[@]}"
```

Expect `Plan: 6 to add, 0 to change, 0 to destroy.`: the IAP API, the `surface` service
account and its datastore grant (declared earlier, not yet applied), the service, and the two
IAP grants.

### Build the image

```sh
docker buildx build --platform linux/amd64 --provenance=false \
  --build-arg CMD=surface --build-arg COMMIT_SHA=<sha> \
  -t us-central1-docker.pkg.dev/forge-wingman/forge-wingman/surface:<sha> --push .
docker buildx imagetools inspect us-central1-docker.pkg.dev/forge-wingman/forge-wingman/surface:<sha>
```

The manifest must list `linux/amd64` alone; Cloud Run rejects an arm64 image. Pass the
digest it prints as `surface_image`.

In zsh, write the tag as `"${R}:${sha}"` when the repository is a variable: `$R:sha` reads `:s...`
as a modifier and pushes to a different repository. Confirm the push reached the registry before
applying: `gcloud artifacts docker tags list us-central1-docker.pkg.dev/forge-wingman/forge-wingman/surface --format='value(tag,version)' | grep <sha>`
must print the digest. `imagetools inspect` on a local build passes even when the push went
elsewhere, and Cloud Run then answers `Image ... not found` and keeps the previous revision
serving.

### Check it

```sh
gcloud run services describe forge-wingman-surface --region=us-central1 --project=forge-wingman
URL=$(tofu output -raw surface_url)
curl -I "$URL"
```

- `describe` shows `Iap Enabled` and a `Ready` condition of True.
- The unauthenticated `curl -I` is refused (a redirect to Google sign-in or a 401/403),
  never a 200.
- The owner's browser, signed in as `surface_owner_email`, reaches `$URL` and the page loads.
- A second targeted plan with the same `T` and `V` arrays reads No changes.

## Deploy

### The dispatcher

`.github/workflows/deploy-dispatcher.yml` deploys the dispatcher job on every push to `main`
that changes `cmd/dispatcher/`, `internal/`, the `Dockerfile`, `go.mod` or `go.sum`. It
builds the image for `linux/amd64` with `CMD=dispatcher` and the commit's sha, pushes it
tagged with that sha, reads the tag back from the registry to confirm it resolves to the
pushed digest, and plans `google_cloud_run_v2_job.dispatcher` alone (`-target`) with that
digest. It applies only when the plan changes one resource, the job, in place, and nothing
but its container image; then it reads the job back and fails unless it runs that digest.
Runs of this workflow queue in one concurrency group and are never cancelled mid-apply; a run whose commit
`main` has since moved past with another dispatcher change skips the apply and leaves it to
the newer run. The surface and the webhook are never planned or applied.

`deploy-dispatcher.yml` has its own `deploy-dispatcher` concurrency group, so a later surface
deploy cannot replace a queued dispatcher deploy (GitHub keeps one pending run per group). It
shares `infra/`'s state with `deploy-surface.yml`, so the two can overlap. Both run
`infra/apply-image.sh`, whose plan and apply each wait up to 5 minutes for the state lock. When
the other deploy applied between this one's plan and apply, OpenTofu refuses the saved plan as
stale; the script then checks `main` again, makes a new plan, checks that it changes the image
alone and applies that, up to three plans in all. Any other error, a lock wait that runs out or
a third stale plan fails the run and says why; re-run it with
`gh workflow run <workflow> --ref main`.

The plan carries the live `LINEAR_DELEGATE` read from the job, so an image-only plan passes;
`dispatcher_settings` comes from `settings.auto.tfvars`. The other image and owner variables
take placeholders.

To deploy `main` as it stands, for example after a merge that changed none of those paths,
run it by hand: `gh workflow run deploy-dispatcher.yml --ref main`. A run from any other
branch stops before signing in.

It runs as `wingman-dispatcher-deploy`, bound to that workflow file on `main` alone:

| Grant | Scope | For |
|---|---|---|
| `roles/artifactregistry.writer` | the `forge-wingman` repository | pushing the image |
| `dispatcherDeployUpdater` (custom) | the `forge-wingman-dispatcher` job | `run.jobs.get`, `run.jobs.update`, `run.operations.get`: updating the job alone, with no `run.jobs.run` or execution control |
| `roles/iam.serviceAccountUser` | the `dispatcher` service account | the job runs as it |
| `roles/storage.objectUser` | `gs://forge-wingman-tfstate`, objects under `infra/` and a listing of that prefix | reading and writing state, and its lock (the bucket keeps versions, so a bad write rolls back) |
| `dispatcherDeployReader` (custom) | the project | `resourcemanager.projects.get`, `resourcemanager.projects.getIamPolicy`, `serviceusage.services.get`, `serviceusage.services.list`, `run.operations.get` |
| `dispatcherDeploySecretReader` (custom) | every app secret (`app_secrets`) | `secretmanager.secrets.get`, `secretmanager.secrets.getIamPolicy`: their metadata, never their value |

The custom roles hold what a plan targeted at the job refreshes besides the job itself:
`google_project_service.this`, the dispatcher service account, the app secrets and the `dispatcher_linear_app` binding, and the operation a job update returns.
A plan targeted at the job refreshes every instance of `google_secret_manager_secret.app`, not
only the two the job reads: planning as the deploy account with a grant on those two failed with
`secretmanager.secrets.get` denied on `linear-review-client-id`, `linear-review-client-secret`
and `linear-webhook-secret`, so the grant covers `app_secrets`. Nothing grants a secret's value,
Firestore, the surface or the webhook. `run.operations.get` is exercised by
the first deploy, since a plan makes no update.

Roll it out once, by the owner:

1. Apply the account and its grants, targeted. Targeting the job's grant pulls the dispatcher
   job into the plan, so `dispatcher_image` and `linear_delegate` take the values it runs
   with; the other variables are unused and take placeholders.

   ```sh
   cd infra
   D=$(gcloud run jobs describe forge-wingman-dispatcher --region=us-central1 --project=forge-wingman \
     --format='value(spec.template.spec.template.spec.containers[0].image)')
   L=$(gcloud run jobs describe forge-wingman-dispatcher --region=us-central1 --project=forge-wingman \
     --format=json | jq -r '.spec.template.spec.template.spec.containers[0].env[] | select(.name=="LINEAR_DELEGATE") | .value')
   T=(-target=google_service_account.dispatcher_deploy
      -target=google_service_account_iam_member.dispatcher_deploy_wif
      -target=google_artifact_registry_repository_iam_member.dispatcher_deploy_push
      -target=google_project_iam_custom_role.dispatcher_deploy_updater
      -target=google_cloud_run_v2_job_iam_member.dispatcher_deploy_updater
      -target=google_service_account_iam_member.dispatcher_deploy_act_as
      -target=google_storage_bucket_iam_member.dispatcher_deploy_state
      -target=google_project_iam_custom_role.dispatcher_deploy_reader
      -target=google_project_iam_member.dispatcher_deploy_reader
      -target=google_project_iam_custom_role.dispatcher_deploy_secret_reader
      -target=google_secret_manager_secret_iam_member.dispatcher_deploy_secret_reader)
   V=(-var="dispatcher_image=${D}" -var="linear_delegate=${L}" -var=webhook_image=x
      -var=surface_image=x -var=surface_owner_email=x@example.com)
   # expect: only additions of the dispatcher_deploy_* resources, 0 to change, 0 to destroy.
   tofu plan "${T[@]}" "${V[@]}"
   tofu apply "${T[@]}" "${V[@]}"
   ```

   Read it back: `gcloud iam service-accounts get-iam-policy "$(tofu output -raw dispatcher_deploy_service_account)"`
   lists the workflow principal for `deploy-dispatcher.yml`.

2. Run the job's plan as the account. Impersonating it needs the token creator role, granted
   for this step and removed after it. Expect `No changes.`

   ```sh
   SA=$(tofu output -raw dispatcher_deploy_service_account)
   D=$(gcloud run jobs describe forge-wingman-dispatcher --region=us-central1 --project=forge-wingman \
     --format='value(spec.template.spec.template.spec.containers[0].image)')
   L=$(gcloud run jobs describe forge-wingman-dispatcher --region=us-central1 --project=forge-wingman \
     --format=json | jq -r '.spec.template.spec.template.spec.containers[0].env[] | select(.name=="LINEAR_DELEGATE") | .value')
   gcloud iam service-accounts add-iam-policy-binding "$SA" --project=forge-wingman \
     --role=roles/iam.serviceAccountTokenCreator --member="user:<owner google account>"
   GOOGLE_IMPERSONATE_SERVICE_ACCOUNT="$SA" GOOGLE_BACKEND_IMPERSONATE_SERVICE_ACCOUNT="$SA" \
     tofu plan -target=google_cloud_run_v2_job.dispatcher \
       -var="dispatcher_image=${D}" -var="linear_delegate=${L}" \
       -var=webhook_image=x -var=surface_image=x -var=surface_owner_email=x@example.com
   gcloud iam service-accounts remove-iam-policy-binding "$SA" --project=forge-wingman \
     --role=roles/iam.serviceAccountTokenCreator --member="user:<owner google account>"
   ```

   A 403 names the permission the account lacks: add it to the custom role whose scope holds
   that resource, apply, and plan again.

3. Set the repository variable `GCP_DISPATCHER_DEPLOY_SERVICE_ACCOUNT`:

   ```sh
   gh variable set GCP_DISPATCHER_DEPLOY_SERVICE_ACCOUNT --body "$(tofu output -raw dispatcher_deploy_service_account)"
   ```

   `GCP_WIF_PROVIDER` is already set. Then merge: a merge changing only `infra/` and `.github/`
   deploys nothing, and the next dispatcher change is the first deploy.

### The surface

`.github/workflows/deploy-surface.yml` deploys the surface on every push to `main` that
changes `cmd/surface/`, `web/`, `internal/`, the `Dockerfile`, `go.mod` or `go.sum`. It
builds the image for `linux/amd64` with `CMD=surface` and the commit's sha, pushes it tagged
with that sha, and plans the surface service alone (`-target`) with the pushed digest. It
applies only when that plan changes one resource, the surface service, in place, and nothing
but its container image; then it reads the service back and fails unless the newest revision
is Ready, takes all the traffic and runs that digest. Runs queue in one concurrency group and
are never cancelled mid-apply; a run whose commit `main` has since moved past with another
surface change skips the apply and leaves it to the newer run. The dispatcher and the webhook
are never planned or applied. The by-hand recipe in [Surface](#surface) still works the same way.

The plan passes the owner's address from the repository variable `WINGMAN_OWNER_EMAIL` as `surface_owner_email`, which the service carries as `WINGMAN_OWNER_EMAIL`; the step fails when the variable is unset.
The first deploy after the owner env was added is refused by the image-only check, because the live service lacks it: apply the surface plan by hand with `surface_owner_email` set (see [Surface](#surface)), then re-run the workflow.

To deploy `main` as it stands, for example after a merge that changed none of those paths,
run it by hand: `gh workflow run deploy-surface.yml --ref main`. A run from any other branch
stops before signing in.

It runs as `wingman-surface-deploy`, bound to that workflow file on `main` alone:

| Grant | Scope | For |
|---|---|---|
| `roles/artifactregistry.writer` | the `forge-wingman` repository | pushing the image |
| `roles/run.developer` | the `forge-wingman-surface` service | updating the service |
| `roles/iam.serviceAccountUser` | the `surface` service account | a revision runs as it |
| `roles/storage.objectUser` | `gs://forge-wingman-tfstate`, objects under `infra/` and a listing of that prefix | reading and writing state, and its lock (the bucket keeps versions, so a bad write rolls back) |
| `surfaceDeployReader` (custom) | the project | `resourcemanager.projects.get`, `resourcemanager.projects.getIamPolicy`, `serviceusage.services.get`, `serviceusage.services.list`, `run.operations.get` |
| `surfaceDeploySecretReader` (custom) | the `surface-merge-token` secret | `secretmanager.secrets.get`, `secretmanager.secrets.getIamPolicy`: its metadata, never its value |

The two custom roles hold what a plan targeted at the surface refreshes besides the service
itself: `data.google_project.this`, `surface_datastore`, `google_project_service.this`, the
merge token and its binding, and the operation a service update returns. **They are to be
confirmed by running the plan as the account** (step 2 below), and `run.operations.get` by the
first deploy, since a plan makes no update. Nothing grants a secret's value, Firestore, the
dispatcher or the webhook.

`settings.auto.tfvars` holds the dispatcher settings both deployables read, so the plan carries
the live values and the image check passes.

### The registry

`registry.tf` brings the hand-made `forge-wingman` repository in with an `import` block. Its
cleanup policy is one rule for every package (`dispatcher`, `surface`, `webhook`): keep the newest
10 versions, and delete a version only when it is also older than 7 days. A keep rule wins where
both match, so nothing younger than 7 days and none of a package's newest 10 is ever deleted. A
count alone gave the surface about 4 days of rollback at ~7.6 merges a day; the time floor holds
1 week for each deployable at any merge rate, and storage at this size is close to free.

A version is one manifest, so a multi-platform push (an index, its platform manifest and its
attestation) counts as three, and older dispatcher and webhook pushes are that shape. Artifact
Registry never deletes a manifest an index still references, and the image each deployable runs
is its package's newest, so the running image and the one before it are always kept. Check that
after any push that is not the newest: a rollback to a digest older than 7 days and outside the
newest 10 would be deletable.

It starts as a dry run (`cleanup_policy_dry_run = true`), which deletes nothing and records what
it would delete as a Data Access audit entry. Those entries exist only because
`google_project_iam_audit_config.registry` turns on Artifact Registry's `DATA_WRITE` audit logs.

#### What the dry run would delete

Before an apply, list each package newest first and compare with the digests that serve; every
running digest must be among its package's newest 10 or younger than 7 days:

```sh
B=us-central1-docker.pkg.dev/forge-wingman/forge-wingman
for p in dispatcher webhook surface; do
  echo "== $p"
  gcloud artifacts docker images list "$B/$p" --include-tags --sort-by=~CREATE_TIME \
    --format='csv[no-heading](version,create_time,tags)' | nl
done
gcloud run jobs describe forge-wingman-dispatcher --region=us-central1 --project=forge-wingman \
  --format='value(spec.template.spec.template.spec.containers[0].image)'
for s in webhook surface; do
  gcloud run services describe "forge-wingman-$s" --region=us-central1 --project=forge-wingman \
    --format='value(spec.template.spec.containers[0].image)'
done
```

After an apply, give the background job a day, then read what it chose:

```sh
gcloud logging read 'protoPayload.methodName:"BatchDeleteVersions" AND protoPayload.request.validateOnly=true' \
  --project=forge-wingman --freshness=2d --format='json(protoPayload.request)'
```

The request lists the version names it would delete (the field holding them is not named on
Artifact Registry's cleanup page, so read the first entry before scripting against it).

None of the names may be a running digest, nor the dispatcher's rollback digest.

### Bootstrap (once, by the owner)

1. Apply the account, its grants and the registry, targeted. Targeting the service's grant pulls
   the surface service into the plan, so `surface_image` takes the digest that serves; the other
   variables are unused and take placeholders.

   ```sh
   cd infra
   IMG=$(gcloud run services describe forge-wingman-surface --region=us-central1 --project=forge-wingman \
     --format='value(spec.template.spec.containers[0].image)')
   T=(-target=google_artifact_registry_repository.images
      -target=google_service_account.surface_deploy
      -target=google_service_account_iam_member.surface_deploy_wif
      -target=google_artifact_registry_repository_iam_member.surface_deploy_push
      -target=google_cloud_run_v2_service_iam_member.surface_deploy_developer
      -target=google_service_account_iam_member.surface_deploy_act_as
      -target=google_storage_bucket_iam_member.surface_deploy_state
      -target=google_project_iam_custom_role.surface_deploy_reader
      -target=google_project_iam_member.surface_deploy_reader
      -target=google_project_iam_custom_role.surface_deploy_secret_reader
      -target=google_secret_manager_secret_iam_member.surface_deploy_secret_reader)
   V=(-var=dispatcher_image=x -var=webhook_image=x -var=linear_delegate=x
      -var="surface_image=${IMG}" -var=surface_owner_email=<owner google account>)
   # expect: Plan: 1 to import, 10 to add, 1 to change, 0 to destroy.
   tofu plan "${T[@]}" "${V[@]}"
   tofu apply "${T[@]}" "${V[@]}"
   ```

   The one change is the registry gaining its cleanup policy. Stop if the surface service
   appears as a change: the digest or the settings do not match what serves.
   Read it back: `gcloud iam service-accounts get-iam-policy "$(tofu output -raw surface_deploy_service_account)"`
   lists the workflow principal for `deploy-surface.yml`, and
   `gcloud artifacts repositories describe forge-wingman --location=us-central1 --project=forge-wingman`
   shows the two cleanup policies.

2. Run the workflow's plan as the account. Impersonating it needs the token creator role, granted
   for this step and removed after it.

   ```sh
   SA=$(tofu output -raw surface_deploy_service_account)
   gcloud iam service-accounts add-iam-policy-binding "$SA" --project=forge-wingman \
     --role=roles/iam.serviceAccountTokenCreator --member="user:<owner google account>"
   GOOGLE_IMPERSONATE_SERVICE_ACCOUNT="$SA" GOOGLE_BACKEND_IMPERSONATE_SERVICE_ACCOUNT="$SA" \
     tofu plan -target=google_cloud_run_v2_service.surface "${V[@]}"
   gcloud iam service-accounts remove-iam-policy-binding "$SA" --project=forge-wingman \
     --role=roles/iam.serviceAccountTokenCreator --member="user:<owner google account>"
   ```

   Expect `No changes.` A 403 names the permission the account lacks: add it to the custom role
   whose scope holds that resource, apply, and plan again. Read the final grants back with
   `gcloud projects get-iam-policy forge-wingman --flatten=bindings --filter="bindings.members:$SA"`.

3. Set the repository variable `GCP_SURFACE_DEPLOY_SERVICE_ACCOUNT` from `surface_deploy_service_account`:

   ```sh
   gh variable set GCP_SURFACE_DEPLOY_SERVICE_ACCOUNT --body "$(tofu output -raw surface_deploy_service_account)"
   ```

   `GCP_WIF_PROVIDER` is already set. Then merge: a merge changing only `infra/` and `.github/`
   deploys nothing, and the next surface change is the first deploy.

### Roll back

List the revisions and send all the traffic to the previous one:

```sh
gcloud run revisions list --service=forge-wingman-surface --region=us-central1 --project=forge-wingman
gcloud run services update-traffic forge-wingman-surface --region us-central1 --project forge-wingman --to-revisions=<previous>=100
```

That pins the traffic, so the next deploy's new revision takes none and its read-back fails.
Once the fix is merged and deployed, return the traffic to the newest revision with
`gcloud run services update-traffic forge-wingman-surface --region us-central1 --project forge-wingman --to-latest`.

### Turning the dry run off

After a week of dry-run logs, read what the policy would have deleted (the `gcloud logging read`
above) and confirm no entry is a digest any deployable runs or would roll back to. Then, in a
change of its own, set `cleanup_policy_dry_run = false` and apply the registry alone:

```sh
tofu apply -target=google_artifact_registry_repository.images \
  -var=dispatcher_image=x -var=webhook_image=x -var=linear_delegate=x -var=surface_image=x -var=surface_owner_email=x
```

## Webhook

`webhook.tf` is the service Linear delivers agent-session events to. It is
public (`invoker_iam_disabled`), because Linear calls without a Google
identity: the `Linear-Signature` HMAC over the body is the gate, and a delivery
older than 60 seconds is refused. A verified `AgentSessionEvent` with action
`created` writes `webhook_sessions/<agent session id>`, posts a `thought` on the
session and starts one execution of the dispatcher job; anything else verified
is answered 200 and ignored. A redelivery of a marked session does neither
again, while a new session on the same issue does both. The poll creates
`runs/<identifier>` exactly once, so however many sessions and schedules wake
it, an issue gets one run.

| Service account | Grants |
|---|---|
| `webhook` | Firestore read/write on every database except `owner`, read `linear-webhook-secret`, `linear-client-id` and `linear-client-secret`, start one execution of the dispatcher job |

`webhook_image` is the image, built with `CMD=webhook`; every apply must pass it,
as it passes `dispatcher_image`. With no signing secret the service still starts
and refuses every delivery with 401, re-reading the secret at most every 30
seconds until it has one, so adding the first value needs no restart. Once it
has a value it keeps it: rotating the signing secret needs a new revision.
The service mints its own Linear token from the client credentials on first
use, mints a successor when Linear refuses it, at most every 30 seconds, and
revokes it on shutdown. A failed wake removes the marker and answers
500, so Linear's retry wakes the job again.

Rollout: push the image, apply, give the Linear app the `webhook_url` output
as its webhook URL with agent session events on, then add the signing secret
Linear issues.

Linear creates a workspace's copy of the app webhook only when that workspace
AUTHORIZES the app, by an authorization-code exchange. Turning webhooks on for an
app the workspace already uses through client-credentials tokens delivers
nothing, and the exchange is refused while such a token exists ("Scope updates
are not supported for client credentials tokens"). So: revoke the client
credentials token (`POST https://api.linear.app/oauth/revoke`), open the
authorize URL with `actor=app`, exchange the returned code and revoke that token,
then let the services mint their own client-credentials tokens again. The workspace's
webhook signs with its own secret, so copy the signing secret again afterwards
and start a new revision.

```sh
printf %s "$SIGNING_SECRET" | gcloud secrets versions add linear-webhook-secret --data-file=-
```

A delivery with no usable `agentSession.id` is refused with 400 and logs
`webhookRejected` with the payload's field names, never its values.

Live check, on a test ticket:

1. Delegate it: a job execution is created within seconds and its poll runs about
   2 minutes later, after the container starts; one `runs/` doc appears,
   and the session shows the `thought`.
2. Force one 500: point the service at a run URI that refuses, delegate a second
   test ticket, then restore the configuration with `tofu apply`. The log must
   show `webhookWakeFailed`, then Linear's retry about a minute later reaching
   `webhookWoke`. A `webhookRejected` with `reason: stale` on the retry means
   Linear resends the original `webhookTimestamp`, and retries can never pass
   the 60-second window.

```sh
gcloud run services update forge-wingman-webhook --region=us-central1 \
  --update-env-vars=DISPATCHER_RUN_URI=https://us-central1-run.googleapis.com/v2/projects/forge-wingman/locations/us-central1/jobs/missing:run
gcloud logging read 'resource.type="cloud_run_revision" AND resource.labels.service_name="forge-wingman-webhook"' --freshness=10m --limit=50
```

### Restricting the webhook to the app database

The webhook's datastore binding carries the runner's allowlist condition (`webhook.tf`), applied alone.
No other identity's binding is in the plan, and no target uses an image, so placeholders do:

```sh
cd infra
V=(-var=dispatcher_image=x -var=webhook_image=x -var=linear_delegate=x -var=surface_image=x -var=surface_owner_email=x)
# expect: Plan: 1 to add, 0 to change, 1 to destroy.  (webhook_datastore, +/- create before destroy)
tofu plan -target=google_project_iam_member.webhook_datastore "${V[@]}"
tofu apply -target=google_project_iam_member.webhook_datastore "${V[@]}"
```

The conditional binding is created before the unconditional one is destroyed, so a delivery
mid-apply still writes its marker. Then read it back:

1. Run the probe in [Owner database, Read it back](#read-it-back). The webhook line must read
   `forge-wingman: w=200 r=200` and `403` on the others; IAM can take a few minutes to apply a change, so
   rerun a `200` on `owner` or `(default)` before treating it as a failure. Delete the `probe/check` documents
   after.
2. Delegate a test ticket and confirm the webhook still records it in `forge-wingman`: the log shows
   `webhookWoke` and a `webhook_sessions/<session id>` document appears.

```sh
gcloud logging read 'resource.type="cloud_run_revision" AND resource.labels.service_name="forge-wingman-webhook" AND "webhookWoke"' \
  --project=forge-wingman --freshness=30m --limit=5
```

## Rolling out the model identity

1. Dispatch `infra-smoke` with `--ref` set to the feature branch and read the
   printed `job_workflow_ref` claims. The GCP steps fail there, since the pool
   trusts `main` only.
2. `tofu plan`, then `tofu apply`. The plan adds resources and changes the
   provider's attribute mapping in place; it destroys nothing.
3. Set `GCP_MODEL_SERVICE_ACCOUNT` from `model_service_account`.
4. Merge.
5. Dispatch `infra-smoke` on `main`: `model` proves the model account's limits,
   and `claims` proves the token carries the `job_workflow_ref` the runner's
   workflow bindings name.
6. Remove `runner_wif` in its own change; `smoke` passing after it proves the
   workflow bindings alone admit the runner.

### The rebase-repair binding

`rebase-repair.yml` runs its agent round under `wingman-model`, so its binding is applied before
the workflow reaches `main`, or the round's first conflict fails at authentication and stops the
run on `rebase-conflict` as if no round ran. Save the plan targeting
`google_service_account_iam_member.model_wif["rebase-repair.yml"]`, check it reads
`Plan: 1 to add, 0 to change, 0 to destroy` and that the one add is that member, apply the saved
plan, then merge. The other three keys of `model_workflows` are already bound, so a destroy or a
second add means the local set differs from what is deployed: stop and compare it with `main`.

## A second repository

A second repository of the same owner can call `run.yml` (`uses: …/run.yml@main`) and get the
identities a run here gets. `caller_repository_ids` admits it on the `github` provider by its
numeric id, and the provider refuses its token unless all of these hold:

| Claim | Must be |
|---|---|
| `repository_id` | this repository's id, or one in `caller_repository_ids` |
| `job_workflow_ref`, for a caller | `run.yml`, `model.yml`, `fix-round.yml`, `rebase-repair.yml` or `pr-review.yml` of this repository at `refs/heads/main` (`caller_workflows` in `identity.tf`) |
| `repository_owner_id` | the owner's id |
| `ref` | `refs/heads/main`, the caller's own branch |

Matching is exact and case-sensitive. The bindings in [Identities](#identities) match on the
workflow file and not on who called it, so without the second row a caller would reach the
account of any bound file that has a `workflow_call` trigger. What a caller reaches:

| Service account | From a caller |
|---|---|
| `runner` | yes, through `run.yml`; not through `infra-smoke.yml` |
| `wingman-model` | yes, through `model.yml`, `fix-round.yml` and `rebase-repair.yml`; not through `model-smoke.yml`, which is callable today |
| `wingman-pr-review` | yes, through `pr-review.yml` ([what that gives it](#calling-the-pull-request-workflows)) |
| `wingman-plans-refresh`, `wingman-surface-deploy`, `wingman-dispatcher-deploy` | no, even if their workflow gains `workflow_call` |
| `wingman-publisher` | no: its binding matches the rule stack's id, which the variable refuses |

A caller chooses the inputs, variables and secrets of the workflow it calls. Whoever can push
to its `main` can therefore act as `runner`, which reads and writes the whole `forge-wingman`
database: admit only a repository you would trust with that.

Its id and name stay out of tracked files, pull requests and Actions logs. The variable is
`sensitive`, so a plan prints `(sensitive value)`; the saved plan file and the state do hold the
id, so keep the file out of the repository and never upload it. The deploy workflows do not
need the id: each plans one Cloud Run resource (`-target`), which does not include the provider,
and refuses any other change.

**Leaving the variable out does not remove access; leaving one id out of the list does.** While
a second repository is admitted the state holds `terraform_data.callers_admitted`, and a plan
that reaches the provider without the variable stops with `Resource instance cannot be
destroyed`. Pass the ids again; do not use the `-exclude` that the error suggests to get past it.
A non-empty list replaces the old one whole, so an admitted id missing from it is removed with no
error: compare the two conditions below before every apply. The guard is part of the
configuration and the state, so plan from an up-to-date `main` (a checkout from before it was
added has no guard), and a restored state that lacks the guard loses the protection too.

### Adding a project, in order

Each step links to its detail. No step needs a new key, but step 2 widens what one existing token
may reach.

1. Set up the repository: everything in [What it must hold](#what-it-must-hold), including the
   `wingman` environment and the two keys copied from Secret Manager
   ([Replacing a key](#replacing-a-key), step 4, and [The App key](#the-app-key), step 3).
2. Install the runner's GitHub App on it, and give the dispatcher's `github-token` the same
   permissions there as on the other listed repositories ([Dispatcher](#dispatcher)). Without them
   GitHub refuses to start its runs.
3. If it is not a Go module, or needs a database or generated code, put its checks in
   `.wingman/checks.json` on its `main`.
4. Copy in the wrappers: `run.yml` below, and `pr-review.yml` and `automerge-withdraw.yml` from
   [Calling the pull request workflows](#calling-the-pull-request-workflows), which also names the
   variable and the settings those two need.
5. [Admit it](#admit-it) to Google Cloud, then [read it back](#read-it-back-1).
6. Leave its automatic merges off, which is how a repository starts.
7. [List it](#list-a-project), last: from the next poll the dispatcher can start runs on it.
8. Run one small ticket. After `pr-review.yml` has posted a real verdict, automatic merges can go
   on: `runner auto-merge -mode on -repo <owner>/<repository>`. On a private repository the
   dispatcher prepares no revert for a merge that broke `main`, since its token cannot read the
   check runs there. It can only send a notice of the failed check, once the App has
   **Checks: Read-only** ([Dispatcher](#dispatcher)), which has not been tried on one yet. Turn
   merges on there only if that is enough.

### What it must hold

GitHub gives a called workflow the caller's checkout, `GITHUB_TOKEN`, variables and environment, so
the second repository holds its own copy of each:

| What | Which |
|---|---|
| `wingman` environment, limited to `main` (steps 1 to 3 of [Moving the keys](#moving-the-keys-once-by-the-owner), with `R` set to that repository) | secrets `OPENCODE_API_KEY` and `WINGMAN_APP_PRIVATE_KEY`; `GEMINI_API_KEY` is optional |
| Repository variables, with the values they have here | `GCP_WIF_PROVIDER`, `GCP_SERVICE_ACCOUNT`, `GCP_MODEL_SERVICE_ACCOUNT`, `WINGMAN_ACCOUNT`, `WINGMAN_AGENT_IMAGE`, `WINGMAN_AGENT_EGRESS`, `WINGMAN_APP_CLIENT_ID`, `WINGMAN_DISPATCHER_RUN_URI`; `WINGMAN_FRONT_END_PATHS` is optional |
| The runner's GitHub App | installed on it |
| Labels | `wingman:auto-merge-eligible` and `wingman:needs-owner` |
| `.github/pull_request_template.md` | without it the `pr-meta` job fails and no PR opens |
| `.github/workflows/ci.yml` | with a `workflow_dispatch` trigger, which the `pr` job starts on the branch |
| `.github/workflows/run.yml` | the wrapper below, under this name: it is the file the dispatcher starts |

Create the environment before the first run. A job naming one that does not exist makes GitHub
create it with no secret and no branch rule, and nothing fails until a key is read. In a private
repository, environment secrets and branch rules need GitHub Pro.

The wrapper, copied as it is:

```yaml
name: run
run-name: ${{ format('run {0}{1}', inputs.run_id, inputs.stage && format(' ({0})', inputs.stage) || '') }}

on:
  workflow_dispatch:
    inputs:
      run_id:
        type: string
        required: true
      model:
        type: string
      review_models:
        type: string
      plan_models:
        type: string
      stage:
        type: string
        default: build
        required: true
      attempt:
        type: string
        default: ''

permissions: {}

jobs:
  run:
    uses: alvintoh/forge-wingman/.github/workflows/run.yml@main
    permissions:
      actions: write
      contents: read
      id-token: write
      pull-requests: read
      statuses: read
    with:
      run_id: ${{ inputs.run_id }}
      model: ${{ inputs.model }}
      review_models: ${{ inputs.review_models }}
      plan_models: ${{ inputs.plan_models }}
      stage: ${{ inputs.stage }}
      attempt: ${{ inputs.attempt }}
    secrets:
      GEMINI_API_KEY: ${{ secrets.GEMINI_API_KEY }}
      OPENCODE_API_KEY: ${{ secrets.OPENCODE_API_KEY }}
      WINGMAN_APP_PRIVATE_KEY: ${{ secrets.WINGMAN_APP_PRIVATE_KEY }}
```

- `@main` is required: Google Cloud admits only that ref of `run.yml`, so a tag or a commit is
  refused at sign-in. A merge here is therefore live in the second repository at once.
- It sets no `concurrency` group. `run.yml` sets `wingman-run-<run id>`, and a wrapper waiting on
  the same group would block its own call.
- Each secret is passed by name, never with `inherit`, and is empty until a job names the environment.
- An empty model list means the runner's own default, so a changed default needs no edit there.
- `run.yml` has the same inputs on both of its triggers, and a new one is added there first: the
  dispatcher's call answers 422 for an input the wrapper does not declare.

A called run differs in one way: it takes no screenshots (`run.yml` limits them to this
repository). Its fix rounds need nothing new passed, but do need both wrappers from
[Calling the pull request workflows](#calling-the-pull-request-workflows). Without `pr-review.yml`
no review posts, so each eligible run waits 45 minutes and records `review not posted: timeout`.
Without `automerge-withdraw.yml`, a merge requested before a fix round stays requested after its
push and can land a commit no review has read. A round runs the repository's `format`, `generate`
and gates before it commits, and one that fails is not pushed. With automatic merges on, a PR
whose review found only medium or low findings is set to merge, so it normally merges with them
and gets no round; a round follows only when that request has not landed within a minute. A person's
push, a branch the dispatcher updates from `main` or a merge ends the rounds without turning the
run red, and the record says the branch moved or the pull request merged. A private repository pays for the
job that waits, up to 50 minutes a wait, as well as for each round. Its `check` job runs the gates
`.wingman/checks.json` names, or four Go steps where `main` has no such file or it names none, so a repository with
neither gates there nor a `go.mod` reports `check` as failing on every PR. Leave its automatic merges
off (`runner auto-merge -repo`) until its own `pr-review.yml` has posted a real verdict.

The run's artifacts belong to the second repository and are readable by whoever can read it. Two
hold its code: `base`, the commit the run started from, and `main-bundle`, the commits `main`
gained since, uploaded only when the branch conflicts with them. A repair of an open pull request
uploads `bundle` and `main-bundle` too. Neither holds a credential, and
both are kept for a day. A build whose only problem was a failing gate adds `gate-output`, the end of
what that gate printed, and `gate-repair`, the repaired branch, kept as long.

### Admit it

Admit it last: from the apply on, a run on its `main` signs in as `runner` and `wingman-model`.

First, a plan with no `caller_repository_ids` must show no change to the provider. The provider
also signs in every run here, so apply while no run is starting. Run the fences below in one
shell, from the repository root, with the placeholders in the first line filled in.

```sh
export TF_VAR_caller_repository_ids="[\"$(gh api 'repos/<owner>/<second repository>' --jq .id)\"]"
P="$(mktemp -d)/callers.plan"
V=(-var=dispatcher_image=x -var=webhook_image=x -var=surface_image=x -var=linear_delegate=x -var=surface_owner_email=x@example.com)
tofu -chdir=infra plan -target=google_iam_workload_identity_pool_provider.github "${V[@]}" -out="$P"
```

The first repository plans as `1 to add, 1 to change, 0 to destroy`: the guard, and the `github`
provider's `attribute_condition` in place. The variable is the whole list, so to admit another,
export every id already admitted and the new one (`'["<id>","<id>"]'`); the guard exists by then,
and it plans as `0 to add, 1 to change, 0 to destroy`.

The plan hides the condition, so print it before and after. This prints the ids: read it in your
own terminal only.

```sh
tofu -chdir=infra show -json "$P" | jq -r '.resource_changes[] | select(.address == "google_iam_workload_identity_pool_provider.github").change | .before.attribute_condition, .after.attribute_condition'
```

Every id in the first line must also be in the second. If one is missing, the apply would remove
that repository: stop, and export the full list. Otherwise apply the saved plan:

```sh
tofu -chdir=infra apply "$P"
rm "$P"
```

A later plan of the provider, or a plan of everything, needs the same `export`.

### Read it back

The live condition carries every id and the five files, and this repository still signs in:

```sh
gcloud iam workload-identity-pools providers describe github --project=forge-wingman --location=global --workload-identity-pool=github --format='value(attributeCondition)'
gh workflow run infra-smoke.yml --ref main
```

Then set `GCP_WIF_PROVIDER`, `GCP_SERVICE_ACCOUNT` and `GCP_MODEL_SERVICE_ACCOUNT` on the second
repository to the values they have here, and prove both directions from its `main`. A call of
`run.yml` signs in. A job in a workflow of its own that uses the same three values is refused at
the auth step.

### Undo

An empty list, not an unset variable, removes every second repository. To remove one of several,
export the list without it and follow the steps above. `P` and `V` are the ones set there; set
them again in a new shell.

```sh
export TF_VAR_caller_repository_ids='[]'
tofu -chdir=infra plan -target=google_iam_workload_identity_pool_provider.github "${V[@]}" -out="$P"
```

It must read `0 to add, 1 to change, 1 to destroy`, where the one destroyed is the guard. Then:

```sh
tofu -chdir=infra apply "$P"
rm "$P"
unset TF_VAR_caller_repository_ids
```

The condition is then `repository_id == "1382834276"` with the owner and `ref` checks, as it was
before. New sign-ins are refused once the change reaches Google; a token already issued lasts
until it expires, up to an hour.

### Calling the pull request workflows

`pr-review.yml` and `automerge-withdraw.yml` run in a calling repository through the two
wrappers below, copied as they are. The event, the variables, the `wingman` environment, its
keys and the job token are then the calling repository's; the code is this repository's `main`.

**Whoever can push to a calling repository's `main` can act as `wingman-pr-review`.** That
identity reads the whole `forge-wingman` database and the review app's Linear client id and
secret, which mint a token that reads every ticket the app can see. The Linear credentials are
the part `run.yml` does not already give such a repository. They can also read the keys in its
`wingman` environment, and its copy of the App key acts on every repository the App is
installed on, this one included.

```yaml
# .github/workflows/pr-review.yml
name: pr-review

on:
  pull_request_target:
    types: [opened, ready_for_review, reopened, synchronize]

permissions: {}

jobs:
  pr-review:
    uses: alvintoh/forge-wingman/.github/workflows/pr-review.yml@main
    permissions:
      contents: read
      id-token: write
      pull-requests: write
      statuses: write
    secrets:
      OPENCODE_API_KEY: ${{ secrets.OPENCODE_API_KEY }}
      WINGMAN_APP_PRIVATE_KEY: ${{ secrets.WINGMAN_APP_PRIVATE_KEY }}
```

```yaml
# .github/workflows/automerge-withdraw.yml
name: automerge-withdraw

on:
  pull_request_target:
    types: [synchronize]

permissions: {}

jobs:
  automerge-withdraw:
    uses: alvintoh/forge-wingman/.github/workflows/automerge-withdraw.yml@main
    permissions:
      contents: write
      pull-requests: write
    secrets:
      WINGMAN_APP_PRIVATE_KEY: ${{ secrets.WINGMAN_APP_PRIVATE_KEY }}
```

- Keep `@main`: Google Cloud admits these files at that ref only.
- Add no `concurrency`: each called file sets its own group, and a wrapper naming the same one
  cancels itself.
- `permissions` is the ceiling for the called jobs. A line missing from it stops the workflow
  before any job starts, with the reason on the run page only.
- Keep this repository public: the `review` job holds no permission, so it could not download
  the actions of a private one.

A merge is requested only while the calling repository's `main` requires every check
`merge_checks` names in its `.wingman/checks.json`, or `go` and `web` when it names none, and
GitHub accepts the request only while that repository allows auto-merge. Without either the job
stays green and nothing merges.

An `OPENCODE_API_KEY` with no value there posts as `No verdict`, which does not hold an eligible
pull request: it merges unreviewed. See one real verdict before turning the repository's choice on
(`runner auto-merge -repo`).

On top of being admitted ([Admit it](#admit-it)) and of what a run needs there (the `wingman`
environment limited to `main` with both keys, the App, `GCP_WIF_PROVIDER`,
`WINGMAN_APP_CLIENT_ID`, `WINGMAN_AGENT_IMAGE` and the two `wingman:` labels), the calling
repository needs:

| What | Value |
|---|---|
| Default branch | `main` |
| Variables | `GCP_PR_REVIEW_SERVICE_ACCOUNT`; `WINGMAN_PR_REVIEW_MODELS` is optional |
| Actions policy | allows `pull_request_target`, this repository's workflows and the actions they use |
| Linear | the ticket's team is one the review app can see |

## Tools mirror

`forge-wingman-tools` (`storage.tf`) holds a copy of each build tool the workflows download
from a GitHub release, read when that download fails (`.github/actions/golangci-lint`). It is
public-read and writable only by the project's identities, and the action checks the pinned
checksum before extracting, so a bad object fails the step rather than installing.

When a tool's pinned version changes, upload the new archive under its release file name,
then check the copy against the checksum the action pins:

```sh
V=2.13.2
A="golangci-lint-${V}-linux-amd64.tar.gz"
curl -fsSL -o "/tmp/$A" "https://github.com/golangci/golangci-lint/releases/download/v${V}/$A"
gcloud storage cp "/tmp/$A" "gs://forge-wingman-tools/$A" --project=forge-wingman
curl -fsSL "https://storage.googleapis.com/forge-wingman-tools/$A" | shasum -a 256
```
