package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

const (
	uploadTimeout       = 30 * time.Second
	stopDetailLimit     = 2048
	logErrorLimit       = 200
	defaultAgentTimeout = 50 * time.Minute
	// bundleName is also named by model.yml's bundle verify and upload and run.yml's fetch.
	bundleName = "wingman.bundle"
)

var modelPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*(/[A-Za-z0-9][A-Za-z0-9._:-]*)+$`)

// ValidModel reports whether model is a provider/model id short enough to record.
func ValidModel(model string) bool {
	return len(model) <= maxModelBytes && modelPattern.MatchString(model)
}

// Provider is model's prefix before its first "/" — "vendor" from
// "vendor/team/model" — matching modelPattern's own requirement that every
// model contain that separator.
func Provider(model string) string {
	if i := strings.IndexByte(model, '/'); i >= 0 {
		return model[:i]
	}
	return model
}

// Agent runs the build model in a directory, continuing session when it is
// non-empty, and streams its events to stdout. rules is the projection's rules
// head, which a harness places ahead of its per-run context; it is empty only on
// a round that starts fresh with no projection, such as the review pass.
type Agent interface {
	Run(ctx context.Context, dir, session, prompt, rules string, stdout, stderr io.Writer) error
}

// BuildDeps are the stores and the agents a build talks to, and where it reports.
type BuildDeps struct {
	Projections ObjectReader
	Completions ObjectCreator
	// Agent runs the build phase, with the repository open for edits.
	Agent Agent
	// PlanAgent runs the plan phase for an M or L ticket, restricted so it
	// cannot edit the worktree or run shell commands.
	PlanAgent Agent
	// ReviewAgent runs the pre-PR loop's review pass (FR-28), restricted the
	// same way PlanAgent is.
	ReviewAgent Agent
	// Checks runs the repository's own quality gates for the pre-PR loop.
	Checks CheckRunner
	// ChecksConfig is the checks file parsed from the starting commit, which
	// Build sets before any agent runs; nil when the commit carries none.
	ChecksConfig *ChecksConfig
	// Setup runs the checks file's setup command before the build agent's first
	// round; nil stops a build whose file has one.
	Setup SetupRunner
	// postgres is unset outside tests.
	postgres postgresOptions
	// RepairGates runs the fixed Go gates a resolved rebase must pass before its
	// commits are handed back when the base carries no checks file naming gates:
	// gofmt, go vet, the build and the package tests. A checks file's gates run
	// through Checks instead; nil refuses a repair whose base names none, so a
	// resolution is never bundled unverified.
	RepairGates RepairGateRunner
	// Format fixes a failing formatting gate in place; nil leaves every gate
	// failure to the build agent.
	Format Formatter
	// PackageTests runs one package's tests, which the pre-PR loop's guard
	// probe breaks a changed Go line against; nil skips Go mutants.
	PackageTests PackageTestRunner
	// WebBun runs bun in the web directory, which the guard probe reads web
	// guards and runs the web tests with; nil skips web guards.
	WebBun WebBunRunner
	// AgentProbe, when set, proves the agent container starts over dir before
	// any agent runs; nil runs agents on the host.
	AgentProbe func(ctx context.Context, dir string) error
	// Progress writes the running build's progress; nil writes none.
	Progress *ProgressReporter
	Report   func(Summary) error
	Logger   *slog.Logger
	Now      func() time.Time
}

// BuildConfig identifies one build.
type BuildConfig struct {
	AttemptID string
	Repo      string
	TempDir   string
	Pointer   string
	Model     string
	// PlanModels is the plan phase's ordered model list: the first entry is the
	// main model and later ones are backups the phase moves to when the one
	// before is unavailable or out of allowance. Each is any well-formed
	// provider/model; they must be distinct, and at least one is required.
	PlanModels []string
	// ReviewModels is FR-14's configuration for the pre-PR loop's review pass
	// (FR-28), ordered like PlanModels: the first entry is the main model and
	// later ones are backups the phase moves to when the one before is
	// unavailable or out of allowance. None may be Model, so the review is
	// never the builder checking its own work.
	ReviewModels []string
	// FixReviewModels are the findings-only reviewers: the first reviews the diff
	// once after the review pass, and its findings join the fix rounds without
	// deciding the verdict. Empty runs none; none may be Model or a fallback.
	FixReviewModels []string
	AgentTimeout    time.Duration
	// Secrets are checked against the branch before it is bundled, so an
	// agent's own API key never reaches the pushed branch.
	Secrets  []string
	Identity Identity
	Ticket   Ticket
	// Guided lets the plan phase ask the owner a decision instead of naming
	// files. Only the plan-stage job sets it: a single-stage build job cannot
	// carry the owner's answer back, so it is never invited to ask.
	Guided bool
}

// BuildResult is what the workflow needs from a build to open the PR.
type BuildResult struct {
	Branch     string
	BundlePath string
	Changed    bool
	// LoopDetail names why the pre-PR loop left the PR a draft, so the PR
	// can say so.
	LoopDetail string
}

// StopError ends a build with an outcome the summary reports. Build has already
// logged it by the time it is returned.
type StopError struct {
	Outcome Outcome
	Reason  StopReason
	Err     error
}

func (s *StopError) Error() string { return fmt.Sprintf("%s (%s): %v", s.Outcome, s.Reason, s.Err) }
func (s *StopError) Unwrap() error { return s.Err }

func stopWith(o Outcome, r StopReason, err error) *StopError {
	return &StopError{Outcome: o, Reason: r, Err: err}
}

// fetchRules reads the rule-stack projection c's pointer names and renders it for
// c's ticket: the projection's sha, its rules head and the ticket's prompt. A
// projection that is missing or not valid is a stop, and one that cannot be read
// an infrastructure failure.
func fetchRules(ctx context.Context, d BuildDeps, c BuildConfig) (sha, rules, prompt string, err error) {
	p, err := FetchBuildProjection(ctx, d.Projections, c.Pointer)
	var missing *MissingError
	switch {
	case errors.As(err, &missing):
		return "", "", "", stopWith(OutcomeStopped, StopProjectionMissing, err)
	case errors.Is(err, ErrPointerInvalid):
		return "", "", "", stopWith(OutcomeStopped, StopProjectionInvalid, err)
	case err != nil:
		return "", "", "", stopWith(OutcomeInfraFailure, StopProjectionRead, err)
	}
	d.Logger.Info("projectionFetched", "sha", p.SHA)
	rules, prompt, err = RenderPromptParts(p.Text, c.Ticket)
	if err != nil {
		return "", "", "", stopWith(OutcomeStopped, StopProjectionInvalid, err)
	}
	return p.SHA, rules, prompt, nil
}

// BranchPrefix starts the name of every branch a run builds on.
const BranchPrefix = "wingman/"

// BranchName is the branch attempt attemptID builds a ticket on, from the
// ticket's BranchSegment.
func BranchName(segment, attemptID string) string {
	return BranchPrefix + segment + "-" + attemptID
}

// localBranch is the worktree's own branch name. It is fixed, not per-run, so
// the branch the agent's context block reports is the same on every run; the
// bundle carries BranchName instead, which is what run.yml pushes.
const localBranch = BranchPrefix + "wt"

// Build checks the identity and the ticket, fetches the projection, plans an M
// or L ticket with edit and bash denied, runs the build agent in a fresh
// worktree, and commits and bundles what it changed.
//
// The summary is reported on every return path, a panic included. The agent
// never runs unless the identity matches, the ticket is buildable, the model is
// well formed and the projection was found and valid. A build that edits a
// file outside its plan is still committed and its summary stays ready; the
// pull request body lists those files and they hold nothing. A build stopped by
// its budget, its agent's deadline or its agent's lack of progress still commits
// and bundles what it edited, never ready, keeping that stop.
//
// A ticket carrying plan files was already planned by the plan stage,
// so Build skips planning. Either way the plan's file list rides in the summary
// for pr-meta, which checks the branch's write set against it.
//
// A checks file's setup command runs once, before the build agent's first round
// and on the starting commit's files. Its time comes out of the build budget.
func Build(ctx context.Context, d BuildDeps, c BuildConfig) (res BuildResult, err error) {
	sum := Summary{DurationsMS: map[string]int64{}, StartedAt: d.Now()}
	defer func() {
		p := recover()
		var s *StopError
		switch {
		case p != nil:
			sum.Outcome, sum.StopReason = OutcomeInfraFailure, StopPanic
			sum.StopDetail = truncate(fmt.Sprint(p), stopDetailLimit)
		case errors.As(err, &s):
			sum.Outcome, sum.StopReason = s.Outcome, s.Reason
			sum.StopDetail = truncate(detail(s.Err), stopDetailLimit)
			d.Logger.Error("runStopped", "reason", string(s.Reason), "phase", string(sum.Phase),
				"err", truncate(s.Err.Error(), logErrorLimit))
		case err != nil:
			sum.Outcome = OutcomeInfraFailure
		}
		// A stop is never a findings-only, needs-owner or checks-failed end: the summary carries
		// the stop, and a summary claiming both is refused, which would lose its
		// findings too.
		if sum.StopReason != "" {
			sum.FindingsOnly, sum.NeedsOwner, sum.ChecksFailed = false, false, false
		}
		if rerr := d.Report(sum); rerr != nil {
			d.Logger.Error("summaryReportFailed", "err", truncate(rerr.Error(), logErrorLimit))
			err = errors.Join(err, fmt.Errorf("%w: %w", ErrSummaryUnreported, rerr))
		} else {
			d.Logger.Info("summaryReported", "outcome", string(sum.Outcome))
		}
		if p != nil {
			panic(p)
		}
	}()

	// timed runs one phase, recording its duration and logging its start. agent
	// and model are the phase's own when it runs one — empty for a phase that
	// runs no agent — so the start line names the harness and model beside the
	// phase.
	timed := func(p Phase, agent Agent, model string, f func() error) error {
		sum.Phase = p
		d.Progress.setPhase(p)
		attrs := []any{"phase", string(p)}
		if agent != nil {
			attrs = append(attrs, "harness", harnessFor(agent, model), "model", model)
		}
		d.Logger.Info("phaseStarted", attrs...)
		start := d.Now()
		ferr := f()
		sum.DurationsMS[string(p)] = d.Now().Sub(start).Milliseconds()
		return ferr
	}

	if err := c.Identity.CheckModel(); err != nil {
		return BuildResult{}, stopWith(OutcomeStopped, StopIdentityMismatch, err)
	}
	if err := c.Ticket.Validate(); err != nil {
		return BuildResult{}, stopWith(OutcomeStopped, StopTicketMissing, err)
	}

	var rules, prompt string
	var cfg *ChecksConfig
	if err := timed(PhaseProjection, nil, "", func() error {
		var err error
		cfg, err = LoadChecksConfig(ctx, c.Repo)
		if err != nil {
			if errors.Is(err, ErrChecksConfigInvalid) {
				if d.Logger != nil {
					d.Logger.Error("checks-config-invalid", "err", truncate(err.Error(), logErrorLimit))
				}
				return stopWith(OutcomeStopped, StopChecksConfigInvalid, err)
			}
			if d.Logger != nil {
				d.Logger.Error("checksConfigUnread", "err", truncate(err.Error(), logErrorLimit))
			}
			return stopWith(OutcomeInfraFailure, StopWorktree, err)
		}
		if !ValidModel(c.Model) {
			return stopWith(OutcomeStopped, StopModelInvalid, errors.New("model is not provider/model"))
		}
		if c.Ticket.Size != "S" {
			if err := ValidatePlanModels(c.PlanModels); err != nil {
				return stopWith(OutcomeStopped, StopModelInvalid, err)
			}
		}
		if err := ValidateReviewModels(c.ReviewModels, c.Model); err != nil {
			return stopWith(OutcomeStopped, StopModelInvalid, err)
		}
		if err := ValidateFixReviewModels(c.FixReviewModels, c.Model); err != nil {
			return stopWith(OutcomeStopped, StopModelInvalid, err)
		}
		// A fix reviewer the builder may run on would be the builder checking its
		// own work, so it is dropped and the next one in order reviews instead.
		c.FixReviewModels = slices.DeleteFunc(slices.Clone(c.FixReviewModels), func(m string) bool {
			builds := runsBuild(m, c.Model)
			if builds {
				d.Logger.Warn("fixReviewDropped", "model", m, "reason", "builder")
			}
			return builds
		})
		// A harness the run is not configured for stops here, before any
		// agent runs (AC7): a plan whose harnesses all lack their key as a
		// missing credential, any other as an invalid model.
		if g, ok := d.Agent.(modelGate); ok {
			models := append([]string{c.Model}, c.ReviewModels...)
			if c.Ticket.Size != "S" {
				models = append(models, c.PlanModels...)
			}
			for _, m := range models {
				err := g.Gate(m)
				var notReady *harnessNotReadyError
				switch {
				case errors.As(err, &notReady):
					return stopWith(OutcomeStopped, StopCredentialAbsent, err)
				case err != nil:
					return stopWith(OutcomeStopped, StopModelInvalid, err)
				}
			}
			// A findings-only reviewer never decides the run, so one the harness
			// cannot run is dropped rather than stopping the build.
			c.FixReviewModels = slices.DeleteFunc(slices.Clone(c.FixReviewModels), func(m string) bool {
				err := g.Gate(m)
				if err != nil {
					d.Logger.Warn("fixReviewDropped", "model", m, "err", truncate(err.Error(), logErrorLimit))
				}
				return err != nil
			})
		}
		sha, r, t, err := fetchRules(ctx, d, c)
		if err != nil {
			return err
		}
		sum.RuleStackSHA = sha
		rules, prompt = r, t
		// Pulled ahead of the first agent, so an image that cannot be had costs
		// no model call. A round pulls again only if it finds the image gone.
		if needsPostgres(cfg) {
			if err := pullPostgres(ctx, d.postgres.withDefaults()); err != nil {
				return stopWith(OutcomeInfraFailure, StopChecksRun, err)
			}
		}
		return nil
	}); err != nil {
		return BuildResult{}, err
	}
	d.ChecksConfig = cfg

	// The pushed branch must stay BranchName, which run.yml and the summary
	// validation check; the worktree instead sits on the fixed localBranch.
	pushBranch := BranchName(c.Ticket.BranchSegment(), c.AttemptID)
	var wt Worktree
	if err := timed(PhaseWorktree, nil, "", func() error {
		var err error
		wt, err = AddWorktree(ctx, c.Repo, filepath.Join(c.TempDir, "wt"), localBranch)
		if err != nil {
			return stopWith(OutcomeInfraFailure, StopWorktree, err)
		}
		if cfg != nil {
			if wt.heldWorkflows, err = allHeldWorkflows(ctx, wt.git, wt.Base, cfg.HeldWorkflows); err != nil {
				return stopWith(OutcomeInfraFailure, StopWorktree, err)
			}
		}
		sum.Branch = pushBranch
		d.Logger.Info("worktreeCreated", "path", wt.Dir, "branch", wt.Branch, "push", pushBranch)
		return nil
	}); err != nil {
		return BuildResult{}, err
	}
	stopProgress := d.Progress.Start(ctx, wt)
	handoff := false
	defer func() { stopProgress(handoff) }()

	if d.AgentProbe != nil {
		if err := timed(PhaseAgentStart, nil, "", func() error {
			if err := d.AgentProbe(ctx, wt.Dir); err != nil {
				return stopWith(OutcomeInfraFailure, StopAgentContainer, err)
			}
			return nil
		}); err != nil {
			return BuildResult{}, err
		}
	}

	// A ticket the plan stage already fronted carries its plan, so the build
	// skips planning; an S ticket is never planned either way.
	var planFiles []string
	if c.Ticket.Size != "S" {
		planFiles = c.Ticket.PlanFiles
		if len(planFiles) == 0 {
			if err := timed(PhasePlan, d.PlanAgent, c.PlanModels[0], func() error {
				var err error
				planFiles, _, err = runPlanPhase(ctx, d, c, wt.Dir, &sum)
				return err
			}); err != nil {
				return BuildResult{}, err
			}
		}
		sum.PlanFiles = planFiles
	}

	var end checkLoopEnd
	var msg CommitMessage
	removeSetup := func() error { return nil }
	defer func() {
		if rerr := removeSetup(); rerr != nil {
			d.Logger.Warn("setupFolderNotRemoved", "err", truncate(rerr.Error(), logErrorLimit))
		}
	}()
	if err := timed(PhaseBuild, d.Agent, c.Model, func() error {
		// With the budget spent the loop below stops the run, so setup is not run.
		if cfg != nil && cfg.Setup != nil && withinBudget(sum.StartedAt, d.Now(), nfr1BuildBudget) {
			start := d.Now()
			remove, err := runSetup(ctx, d, wt.Base, *cfg.Setup)
			if err != nil {
				return stopWith(OutcomeInfraFailure, StopChecksRun, err)
			}
			removeSetup = remove
			d.Logger.Info("setupRan", "durationMS", d.Now().Sub(start).Milliseconds())
		}
		var err error
		end, err = runBuildTries(ctx, d, c, &wt, &sum, rules, prompt, &msg)
		return err
	}); err != nil {
		var stop *StopError
		if !errors.As(err, &stop) || !keepsWork(stop.Reason) {
			return BuildResult{}, err
		}
		wt.leaveNested = sum.testsNest
		pending, perr := wt.PendingFiles(ctx)
		if perr != nil {
			d.Logger.Error("pendingFilesUnread", "err", truncate(perr.Error(), logErrorLimit))
			return BuildResult{}, err
		}
		if len(pending) == 0 {
			return BuildResult{}, err
		}
		var bundle string
		if cerr := timed(PhaseCommit, nil, "", func() error {
			var cerr error
			bundle, cerr = commitWork(ctx, d, c, wt, &sum, msg, pushBranch)
			return cerr
		}); cerr != nil {
			return BuildResult{}, cerr
		}
		if bundle == "" {
			sum.Phase = PhaseBuild
			return BuildResult{}, err
		}
		sum.Phase = PhaseBuild
		sum.Outcome, sum.StopReason = stop.Outcome, stop.Reason
		sum.StopDetail = truncate(detail(stop.Err), stopDetailLimit)
		loopDetail := detailParts(leftOutDetail(sum.leftOut), keptWorkDetail(stop))
		sum.LoopDetail = startAndEnd(loopDetail, stopDetailLimit)
		d.Logger.Error("runStopped", "reason", string(stop.Reason), "phase", string(sum.Phase),
			"err", truncate(stop.Err.Error(), logErrorLimit), "keptFiles", len(sum.EditedFiles))
		return BuildResult{Branch: pushBranch, BundlePath: bundle, Changed: true, LoopDetail: loopDetail}, nil
	}

	ready, loopDetail := end.ok, end.detail
	var settingStop *StopError
	if end.ok {
		// Unlike the check loop above, a review-phase failure does not stop the
		// build: it forces a draft naming the failure instead (FR-5). A formatter
		// that touched a file outside the run's diff, or may still be running,
		// stops the build before the commit stages that file; a provider refusing
		// the model over a plan setting keeps the draft but records the stop once the work is bundled.
		var unfitStop *StopError
		_ = timed(PhaseReview, d.ReviewAgent, c.ReviewModels[0], func() error {
			var rerr error
			ready, loopDetail, rerr = runReview(ctx, d, c, wt, &sum, rules, end.session, end.round, &msg)
			if rerr != nil {
				ready = false
				loopDetail = reviewFailureDetail(rerr)
				var s *StopError
				reason := StopReason("")
				if errors.As(rerr, &s) {
					reason = s.Reason
					if commitsNothing(rerr) {
						unfitStop = s
					}
					if reason == StopProviderSetting {
						settingStop = s
					}
				}
				d.Logger.Error("reviewFailed", "reason", string(reason), "err", truncate(detail(rerr), logErrorLimit))
			}
			return nil
		})
		// The fix-review pass runs inside the review phase but records its own
		// time, so the review phase's time leaves it out.
		sum.DurationsMS[string(PhaseReview)] -= sum.DurationsMS[string(PhaseFixReview)]
		if unfitStop != nil {
			return BuildResult{}, unfitStop
		}
	}

	sum.Ready = ready
	// A build that changed nothing fails its checks with no detail.
	sum.ChecksFailed = !end.ok && loopDetail != ""
	sum.LoopDetail = startAndEnd(loopDetail, stopDetailLimit)
	res = BuildResult{Branch: pushBranch, LoopDetail: loopDetail}
	wt.leaveNested = sum.testsNest
	if err := timed(PhaseCommit, nil, "", func() error {
		bundle, err := commitWork(ctx, d, c, wt, &sum, msg, pushBranch)
		if err != nil {
			return err
		}
		if bundle == "" {
			sum.Outcome = OutcomeNoChanges
			return nil
		}
		res.BundlePath, res.Changed = bundle, true
		res.LoopDetail = detailParts(leftOutDetail(sum.leftOut), loopDetail)
		sum.LoopDetail = startAndEnd(res.LoopDetail, stopDetailLimit)
		sum.Outcome = OutcomeBuilt
		return nil
	}); err != nil {
		return BuildResult{}, err
	}
	if settingStop != nil {
		sum.Phase = PhaseReview
		sum.Outcome, sum.StopReason = OutcomeStopped, StopProviderSetting
		sum.StopDetail = truncate(detail(settingStop.Err), stopDetailLimit)
	}
	handoff = sum.StopReason == ""
	return res, nil
}

// keepsWork reports whether a build stopped for reason still commits the
// edits it left, as a draft that keeps the stop.
func keepsWork(reason StopReason) bool {
	return reason == StopRunBudget || reason == StopAgentTimeout || reason == StopAgentNoProgress
}

// keptWorkDetail tells the draft's reader that a stopped build's edits are
// unfinished, and why it stopped.
func keptWorkDetail(stop *StopError) string {
	return fmt.Sprintf("the build stopped before it finished (%s), so this holds only the edits it had made: %s",
		stop.Reason, detail(stop.Err))
}

// leftOutDetail tells the draft's reader that n nested repositories are not in
// it, and is empty for none.
func leftOutDetail(n int) string {
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("the run's tests create nested git repositories in the worktree; %d left out of this commit", n)
}

// commitWork verifies the worktree, commits its pending edits under msg and
// bundles them as pushBranch, recording the commit on sum. It returns the
// bundle's path, empty when the commit held no file. A nested repository the
// commit leaves out holds the PR as a draft.
func commitWork(ctx context.Context, d BuildDeps, c BuildConfig, wt Worktree, sum *Summary, msg CommitMessage, pushBranch string) (bundle string, err error) {
	if err := wt.Verify(ctx); err != nil {
		switch {
		case errors.Is(err, ErrGitTampered):
			return "", stopWith(OutcomeStopped, StopGitTampered, err)
		case errors.Is(err, ErrHeadMoved):
			return "", stopWith(OutcomeStopped, StopHeadMoved, err)
		}
		return "", stopWith(OutcomeInfraFailure, StopCommit, err)
	}
	if wt.leaveNested {
		left, err := wt.untrackedRepositories(ctx)
		if err != nil {
			return "", stopWith(OutcomeInfraFailure, StopCommit, err)
		}
		if sum.leftOut = len(left); len(left) > 0 {
			sum.Ready, sum.FindingsOnly, sum.NeedsOwner, sum.ChecksFailed = false, false, false, false
			d.Logger.Warn("nestedRepositoriesLeftOut", "count", len(left), "paths", truncate(fmt.Sprintf("%q", left), logErrorLimit))
		}
	}
	only, err := dropWorkflowChanges(ctx, d, c, wt, sum)
	if err != nil {
		return "", stopWith(OutcomeInfraFailure, StopCommit, err)
	}
	if only {
		return "", workflowStop(sum.WorkflowChanges)
	}
	if msg.Subject == "" {
		pending, err := wt.PendingFiles(ctx)
		if err != nil {
			return "", stopWith(OutcomeInfraFailure, StopCommit, err)
		}
		msg = FallbackCommitMessage(c.Ticket, pending)
		d.Logger.Info("commitMessageFallback")
	}
	// Before the commit, for the agent's own commits, and after it, for what
	// staging did to a workflow file.
	if err := wt.verifyWorkflows(ctx, c.Secrets); err != nil {
		return "", err
	}
	files, err := wt.Commit(ctx, msg.Text())
	if err != nil {
		return "", stopWith(OutcomeInfraFailure, StopCommit, err)
	}
	sum.CommitSubject, sum.CommitBody, sum.PRSummary = msg.Subject, msg.Body, msg.Summary
	sum.EditedFiles = files
	if err := wt.verifyWorkflows(ctx, c.Secrets); err != nil {
		return "", err
	}
	if len(files) > 0 {
		if sum.DiffLines, err = wt.DiffLines(ctx); err != nil {
			return "", stopWith(OutcomeInfraFailure, StopCommit, err)
		}
	}
	d.Logger.Info("changesCommitted", "files", len(files))
	if len(files) == 0 {
		return "", nil
	}
	for _, secret := range c.Secrets {
		if err := wt.CheckSecret(ctx, secret); err != nil {
			if errors.Is(err, ErrSecretInBranch) {
				return "", stopWith(OutcomeStopped, StopSecretInBranch, err)
			}
			return "", stopWith(OutcomeInfraFailure, StopCommit, err)
		}
	}
	bundle = filepath.Join(c.TempDir, bundleName)
	if err := wt.Bundle(ctx, bundle, pushBranch); err != nil {
		return "", stopWith(OutcomeInfraFailure, StopCommit, err)
	}
	return bundle, nil
}

// runPlanPhase fetches the plan projection, runs the plan agent in dir
// under the ticket's plan models, and returns the repository-relative files
// the plan names, or — when the phase is guided and the plan asks instead — the
// owner decision it raised. A decision that breaks one of decision.go's bounds
// gets one more round, told which rule it broke, and the corrected reply is
// judged by the same re-check; a plan still invalid then stops the run.
// Both Build and the plan stage's own dispatch share it, so a ticket is
// planned the same way whichever stage runs it.
func runPlanPhase(ctx context.Context, d BuildDeps, c BuildConfig, dir string, sum *Summary) ([]string, *Decision, error) {
	p, err := FetchPlanProjection(ctx, d.Projections, c.Pointer)
	var missing *MissingError
	switch {
	case errors.As(err, &missing):
		return nil, nil, stopWith(OutcomeStopped, StopProjectionMissing, err)
	case errors.Is(err, ErrPointerInvalid):
		return nil, nil, stopWith(OutcomeStopped, StopProjectionInvalid, err)
	case err != nil:
		return nil, nil, stopWith(OutcomeInfraFailure, StopProjectionRead, err)
	}
	planRules, planPrompt, err := PlanPrompt(p.Text, c.Ticket, c.Guided)
	if err != nil {
		return nil, nil, stopWith(OutcomeStopped, StopProjectionInvalid, err)
	}
	timeout, inBudget := roundTimeout(c.AgentTimeout, sum.StartedAt, d.Now(), nfr1BuildBudget, 0)
	if !inBudget {
		return nil, nil, stopWith(OutcomeStopped, StopRunBudget, errors.New(stageBudgetSpent("build", nfr1BuildBudget)))
	}
	call := agentCall{Phase: PhasePlan, Round: 1, Model: c.PlanModels[0], Rules: planRules, Timeout: timeout}
	text, session, round, err := runAgentInOrder(ctx, d, c, call, c.PlanModels, d.PlanAgent, dir, planPrompt, sum, sum.StartedAt, nfr1BuildBudget, 0)
	if err != nil {
		return nil, nil, err
	}
	files, decision, err := parsePlanArtifacts(text, c.Guided)
	if breaksDecisionBound(err) {
		// A decision that broke a bound is the one plan artifact the model can
		// be asked to correct: one more round in the same session, told which
		// rule it broke, judged by the same re-check.
		timeout, inBudget := roundTimeout(c.AgentTimeout, sum.StartedAt, d.Now(), nfr1BuildBudget, 0)
		if !inBudget {
			return nil, nil, stopWith(OutcomeStopped, StopRunBudget, errors.New(stageBudgetSpent("build", nfr1BuildBudget)))
		}
		d.Logger.Info("planDecisionCorrection", "round", round+1, "rule", detail(err))
		// Each substitution adds one round, so the model that answered sits
		// round-call.Round into the order, and the session it opened belongs to it.
		remaining := c.PlanModels[round-call.Round:]
		round++
		correction := agentCall{Phase: PhasePlan, Round: round, Model: remaining[0], Session: session,
			Rules: planRules, Timeout: timeout}
		text, _, _, err = runAgentInOrder(ctx, d, c, correction, remaining, d.PlanAgent, dir,
			planDecisionCorrectionPrompt(err), sum, sum.StartedAt, nfr1BuildBudget, 0)
		if err != nil {
			return nil, nil, err
		}
		files, decision, err = parsePlanArtifacts(text, c.Guided)
	}
	if err != nil {
		return nil, nil, stopWith(OutcomeStopped, StopPlanInvalid, err)
	}
	if decision != nil {
		d.Logger.Info("planDecisionParsed", "options", len(decision.Options), "context", len(decision.Context))
		return nil, decision, nil
	}
	d.Logger.Info("planFilesParsed", "files", len(files))
	return files, nil, nil
}

// agentCall is one agent invocation's identity within a build: which
// phase and round it belongs to, which model runs it, the session it
// continues (empty for a fresh one), the projection's rules head it carries
// (empty for the review pass, which starts fresh), its own deadline, and — for
// a round the check or review loop drove — what drove it (FR-6).
type agentCall struct {
	Phase   Phase
	Round   int
	Model   string
	Session string
	Rules   string
	Detail  string
	Timeout time.Duration
}

// runAgent runs agent under call's own deadline with its events captured in a
// file, uploads them to the completions bucket, appends the round's usage to
// the summary as a Step, and returns the agent's final text and the session
// id it reports, so a caller can feed it back on a later round.
func runAgent(ctx context.Context, d BuildDeps, c BuildConfig, call agentCall, agent Agent, dir, prompt string, sum *Summary) (string, string, error) {
	start := d.Now()
	completions := completionsObject(c.AttemptID, call.Phase, call.Round)
	stderrObject := strings.TrimSuffix(completions, ".jsonl") + ".stderr.log"
	roundSuffix := string(call.Phase) + "-" + strconv.Itoa(call.Round)
	events := filepath.Join(c.TempDir, "completions-"+c.AttemptID+"-"+roundSuffix+".jsonl")
	stderrPath := filepath.Join(c.TempDir, "agent-"+c.AttemptID+"-"+roundSuffix+".stderr")
	out, err := os.Create(events)
	if err != nil {
		return "", "", stopWith(OutcomeInfraFailure, StopCompletions, err)
	}
	defer func() { _ = out.Close() }()
	errOut, err := os.Create(stderrPath)
	if err != nil {
		return "", "", stopWith(OutcomeInfraFailure, StopCompletions, err)
	}
	defer func() { _ = errOut.Close() }()

	timeout := call.Timeout
	if timeout <= 0 {
		timeout = defaultAgentTimeout
	}
	agentCtx, cancel := context.WithTimeout(ctx, timeout)
	runCtx, stopRun := context.WithCancel(agentCtx)
	tap := newProgressTap(call.Phase, stopRun, d.Progress.countStep)
	runErr := agent.Run(runCtx, dir, call.Session, prompt, call.Rules, io.MultiWriter(out, tap), errOut)
	tap.finish()
	delivered := runCtx.Err() != nil
	timedOut := errors.Is(agentCtx.Err(), context.DeadlineExceeded)
	stopRun()
	cancel()

	for _, u := range []struct {
		name string
		f    *os.File
	}{{completions, out}, {stderrObject, errOut}} {
		if _, err := u.f.Seek(0, io.SeekStart); err != nil {
			return "", "", stopWith(OutcomeInfraFailure, StopCompletions, err)
		}
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), uploadTimeout)
		err := d.Completions.CreateObject(uctx, u.name, u.f)
		cancel()
		if err != nil {
			return "", "", stopWith(OutcomeInfraFailure, StopCompletions, fmt.Errorf("uploading %s: %w", u.name, err))
		}
	}

	step := Step{Phase: call.Phase, Round: call.Round, Model: call.Model, Harness: harnessFor(agent, call.Model),
		CompletionsObject: completions, Detail: truncate(call.Detail, stopDetailLimit), At: start}
	if _, err := out.Seek(0, io.SeekStart); err != nil {
		addUsageWarning(sum, err.Error())
	} else if usage, err := meterUsage(out, call.Model, providers.RatesFor); err != nil {
		addUsageWarning(sum, err.Error())
	} else {
		step.Tokens = usage
	}
	var text, sessionID string
	if _, err := out.Seek(0, io.SeekStart); err == nil {
		text, _ = FinalText(out)
	}
	if _, err := out.Seek(0, io.SeekStart); err == nil {
		sessionID, _ = SessionID(out)
	}
	// A round past the first continues an earlier session (call.Session is
	// non-empty); an empty sessionID here means the agent reported no session
	// id at all, so the NEXT round would silently start a fresh session with
	// none of this run's history. Round 1 legitimately starting fresh never
	// warns.
	if call.Round > 1 && sessionID == "" {
		addUsageWarning(sum, fmt.Sprintf("round %d reported no session id: continuity with earlier rounds may be lost", call.Round))
	}
	step.DurationMS = d.Now().Sub(start).Milliseconds()
	sum.Steps = append(sum.Steps, step)
	prog := readProgress(out, sum)
	// The phase's prompt-cache figures are read from the same events, once the
	// step is in place so its own tokens count toward the phase's total.
	if _, err := out.Seek(0, io.SeekStart); err == nil {
		requests, _ := RequestUsage(out)
		for i, r := range requests {
			d.Logger.Info("modelRequest", "phase", string(call.Phase), "round", call.Round, "request", i+1,
				"input", r.Input, "cacheRead", r.CacheRead, "output", r.Output)
		}
		recordPhaseCache(sum, call.Phase, requests)
	}
	d.Logger.Info("agentFinished", "phase", string(call.Phase), "round", call.Round, "steps", step.Tokens.Steps,
		"input", step.Tokens.Input, "output", step.Tokens.Output, "cacheRead", step.Tokens.CacheRead,
		"cost", step.Tokens.Cost, "usageWarning", sum.UsageWarning != "")

	// A real failure or timeout is classified first; no-progress wins only when our own stop, or a clean exit, ended the run.
	switch {
	case timedOut:
		logAgentFailure(d.Logger, call, OutcomeAgentFailed, StopAgentTimeout, runErr, stderrPath, c.Secrets)
		return text, sessionID, stopWith(OutcomeAgentFailed, StopAgentTimeout, fmt.Errorf("agent exceeded %s", timeout))
	case runErr != nil && (!tap.didStop() || !endedByOurStop(runErr, delivered)):
		outcome, reason, setting := classifyAgentFailure(agent, Provider(call.Model), stderrPath, runErr)
		logAgentFailure(d.Logger, call, outcome, reason, runErr, stderrPath, c.Secrets)
		if setting != "" {
			runErr = fmt.Errorf("the provider refused %s until its plan setting %q is changed: %w", call.Model, setting, runErr)
		}
		return text, sessionID, stopWith(outcome, reason, runErr)
	case tap.didStop() || prog.stalled(call.Phase):
		d.Logger.Warn("agentNoProgress", "phase", string(call.Phase), "round", call.Round,
			"steps", prog.noProgress, "peakContext", prog.peakContext)
		return text, sessionID, stopWith(OutcomeAgentFailed, StopAgentNoProgress, errors.New(prog.stalledDetail()))
	}
	return text, sessionID, nil
}

// endedByOurStop reports whether err is what an agent returns after the runner's own cancel was delivered: a cancelled context or a signalled exit; without a delivered cancel any kill is a failure.
func endedByOurStop(err error, delivered bool) bool {
	if !delivered {
		return false
	}
	if errors.Is(err, context.Canceled) {
		return true
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return false
	}
	switch exit.ExitCode() {
	case -1, 137, 143:
		return true
	}
	return false
}

// recordPhaseCache records phase's own prompt-cache figures in sum from the
// round's requests and the phase's steps: the first request the phase made,
// kept from its first round that reported one, and the cached share of every
// input token the phase has read. A phase's later round moves the share without
// moving its first-request figures (AC1).
func recordPhaseCache(sum *Summary, phase Phase, requests []Usage) {
	if len(requests) == 0 {
		return
	}
	if sum.Cache == nil {
		sum.Cache = map[string]PhaseCache{}
	}
	key := string(phase)
	c, seen := sum.Cache[key]
	if !seen {
		c.FirstFresh, c.FirstCached = requests[0].Input, requests[0].CacheRead
	}
	var fresh, cached int64
	for _, st := range sum.Steps {
		if st.Phase == phase {
			fresh += st.Tokens.Input
			cached += st.Tokens.CacheRead
		}
	}
	c.CachedShare = CachedShare(fresh, cached)
	sum.Cache[key] = c
}

// addUsageWarning appends warning to the summary's usage warning.
func addUsageWarning(sum *Summary, warning string) {
	if sum.UsageWarning == "" {
		sum.UsageWarning = warning
	} else {
		sum.UsageWarning += "; " + warning
	}
}

// meterUsage totals a run's event stream, pricing it from the plan's rates for
// model, so a figure that is absent or wrong is still priced (FR-22). A model
// the plan does not price keeps the harness's figures.
func meterUsage(r io.Reader, model string, ratesFor func(string) (providers.Rates, bool)) (Usage, error) {
	rates, ok := ratesFor(model)
	if !ok {
		return SumUsage(r)
	}
	return sumUsage(r, &rates)
}

// ValidatePlanModels reports whether models is a usable plan list: at least
// one entry, each well formed and none repeated.
func ValidatePlanModels(models []string) error {
	return validateModelList("plan", models)
}

// ValidateReviewModels reports whether models is a usable review list: at
// least one entry, each well formed and none repeated, and none the build
// model or one of its fallbacks, so the review never runs on a model the
// builder itself may run.
func ValidateReviewModels(models []string, build string) error {
	if err := validateModelList("review", models); err != nil {
		return err
	}
	return notBuilder("review", models, build)
}

// ValidateFixReviewModels reports whether models is a usable fix-review list:
// empty, or each well formed and none repeated, with at least one that is not
// the build model or one of its fallbacks. Build drops the ones that are.
func ValidateFixReviewModels(models []string, build string) error {
	if len(models) == 0 {
		return nil
	}
	if err := validateModelList("fix-review", models); err != nil {
		return err
	}
	if !slices.ContainsFunc(models, func(m string) bool { return !runsBuild(m, build) }) {
		return fmt.Errorf("every fix-review model of %q is the build model or one of its fallbacks", models)
	}
	return nil
}

// notBuilder reports a model of models that the build may run on. label names
// the list in the error.
func notBuilder(label string, models []string, build string) error {
	for _, m := range models {
		if runsBuild(m, build) {
			return fmt.Errorf("%s model %q is the build model or one of its fallbacks", label, m)
		}
	}
	return nil
}

// runsBuild reports whether model is one the build may run on: the build model,
// or one of the fallbacks the build phase moves along when it is unavailable.
func runsBuild(model, build string) bool {
	return model == build || slices.Contains(fallbackModels(build), model)
}

// validateModelList reports whether models is a usable ordered list: at least
// one entry, each well formed and none repeated. label names the list in the
// errors.
func validateModelList(label string, models []string) error {
	if len(models) == 0 {
		return fmt.Errorf("%s models: at least one model is required", label)
	}
	seen := map[string]bool{}
	for _, m := range models {
		switch {
		case !ValidModel(m):
			return fmt.Errorf("%s model %q is not provider/model", label, m)
		case seen[m]:
			return fmt.Errorf("%s model %q is listed twice", label, m)
		}
		seen[m] = true
	}
	return nil
}

// runAgentInOrder runs call via runAgent on each of models in turn, advancing
// on an availability-classified failure (StopModelUnavailable) and on an
// exhausted allowance too. Each attempt is
// its own Step under an incrementing Round so every model tried is recorded
// (AC1). It reports the round its last attempt used, so a caller numbering
// further rounds for this phase continues from there rather than reusing one.
// Once the order is exhausted it stops the build with the last failure's own
// classification: OutcomeInfraFailure/StopModelUnavailable, or
// OutcomeBudgetStop/StopAllowanceExhausted, neither of which names an escalation
// tier. started, budget and minStart are the stage that owns the call's budget,
// so a later attempt's deadline is recomputed from the time then left in that
// stage: earlier attempts cannot stretch the stage past its own budget, and a
// substitution the stage no longer leaves time for is not attempted at all.
func runAgentInOrder(ctx context.Context, d BuildDeps, c BuildConfig, call agentCall, models []string, agent Agent, dir, prompt string, sum *Summary, started time.Time, budget, minStart time.Duration) (text, session string, round int, err error) {
	round = call.Round
	var lastErr *StopError
	for i, model := range models {
		attempt := call
		attempt.Model, attempt.Round = model, round
		if i > 0 {
			timeout, inBudget := roundTimeout(c.AgentTimeout, started, d.Now(), budget, minStart)
			if !inBudget {
				d.Logger.Info("modelSubstitutionSkipped", "phase", string(call.Phase), "reason", "budget")
				break
			}
			attempt.Timeout = timeout
		}
		text, session, err = runAgent(ctx, d, c, attempt, bindModel(agent, model), dir, prompt, sum)
		if err == nil {
			return text, session, round, nil
		}
		var s *StopError
		if !errors.As(err, &s) || !movesToNextModel(s.Reason) {
			return text, session, round, err
		}
		lastErr = s
		if i+1 >= len(models) {
			break
		}
		round++
		d.Logger.Warn("modelSubstituted", "phase", string(call.Phase), "reason", string(s.Reason), "from", model, "to", models[i+1])
	}
	if lastErr.Reason == StopAllowanceExhausted {
		return "", "", round, stopWith(OutcomeBudgetStop, StopAllowanceExhausted,
			fmt.Errorf("allowance order for %s exhausted: %w", models[0], lastErr))
	}
	return "", "", round, stopWith(OutcomeInfraFailure, StopModelUnavailable,
		fmt.Errorf("availability order for %s exhausted: %w", models[0], lastErr))
}

// movesToNextModel reports whether a stop of reason sends a phase on to its next
// model: unavailability, or an exhausted allowance, which advances along the
// phase's own ordered fallbacks.
func movesToNextModel(reason StopReason) bool {
	return reason == StopModelUnavailable || reason == StopAllowanceExhausted
}

// harnessFor names the harness agent runs model through, empty when the agent
// routes no harness (anything but a Router) or the model's plan names none the
// run can use.
func harnessFor(agent Agent, model string) string {
	if n, ok := agent.(harnessNamer); ok {
		return n.HarnessFor(model)
	}
	return ""
}

// modelBinder is implemented by an agent whose model can be swapped per attempt.
type modelBinder interface {
	WithModel(model string) Agent
}

// bindModel returns agent running model, or agent unchanged when it cannot be rebound.
func bindModel(agent Agent, model string) Agent {
	if b, ok := agent.(modelBinder); ok {
		return b.WithModel(model)
	}
	return agent
}

// classifyStderrTail is how much of the agent's stderr the failure classifiers
// read, taken from the END: an exhaustion message is the process's last output
// before it exits. Bounding the read also keeps a runaway stream from being
// loaded into memory on the one path meant to handle a bad run gracefully.
const classifyStderrTail = 64 << 10

const logStderrTail = 2 << 10

const redactedMarker = "[redacted]"

// classifyAgentFailure reads a bounded tail of the agent's stderr file and
// classifies the failure. A read it cannot perform falls back to the ordinary
// agent-failure classification, never to a false budget stop.
func classifyAgentFailure(agent Agent, provider, stderrPath string, exitErr error) (Outcome, StopReason, string) {
	raw, err := readTail(stderrPath, classifyStderrTail)
	if err != nil {
		return OutcomeAgentFailed, StopAgentExit, ""
	}
	return classifyAgentStderr(agent, provider, string(raw), exitErr)
}

// classifyAgentStderr classifies a failed run from the stderr its caller hands
// it, in this order: a provider's refusal naming a plan setting, returned as the
// third result, then the agent's own harness rules when it has them, and
// otherwise the build path's assumed provider markers. A failed model there only
// advances to its fallback; a review does not use this fallback, since its merge
// reads only the harness report (classifyReviewFailure).
func classifyAgentStderr(agent Agent, provider, stderr string, exitErr error) (Outcome, StopReason, string) {
	if setting, ok := providers.SettingFor(provider, stderr); ok {
		return OutcomeStopped, StopProviderSetting, setting
	}
	if c, ok := agent.(failureClassifier); ok {
		outcome, reason := c.Classify(stderr, exitErr)
		return outcome, reason, ""
	}
	outcome, reason := classifyMarkers(stderr)
	return outcome, reason, ""
}

// logAgentFailure logs why an agent run failed: its classification, its exit
// code (-1 when it did not exit) and the last logStderrTail bytes of its stderr
// with every secret redacted.
func logAgentFailure(logger *slog.Logger, call agentCall, outcome Outcome, reason StopReason, runErr error, stderrPath string, secrets []string) {
	exitCode := -1
	var exit *exec.ExitError
	if errors.As(runErr, &exit) {
		exitCode = exit.ExitCode()
	}
	longest := 0
	for _, s := range secrets {
		longest = max(longest, len(s))
	}
	raw, _ := readTail(stderrPath, int64(logStderrTail+longest))
	logger.Warn("agentFailed", "phase", string(call.Phase), "round", call.Round, "model", call.Model,
		"outcome", string(outcome), "reason", string(reason), "exitCode", exitCode,
		"stderrTail", redactedTail(raw, logStderrTail, secrets))
}

// redactedTail is the last limit bytes of b with every occurrence of a
// non-empty secret replaced by redactedMarker, and invalid UTF-8 dropped.
//
// An occurrence the cut would split is dropped whole, so b should carry the
// longest secret's length beyond limit for one ending inside the tail to be
// redacted rather than dropped.
func redactedTail(b []byte, limit int, secrets []string) string {
	var spans [][2]int
	for _, s := range secrets {
		if s == "" {
			continue
		}
		for from := 0; ; {
			i := bytes.Index(b[from:], []byte(s))
			if i < 0 {
				break
			}
			spans = append(spans, [2]int{from + i, from + i + len(s)})
			from += i + 1
		}
	}
	slices.SortFunc(spans, func(x, y [2]int) int { return x[0] - y[0] })
	cut := max(len(b)-limit, 0)
	var out strings.Builder
	for _, sp := range spans {
		switch {
		case sp[1] <= cut:
			continue
		case sp[0] < cut:
			cut = sp[1]
			continue
		}
		out.Write(b[cut:sp[0]])
		out.WriteString(redactedMarker)
		cut = sp[1]
	}
	out.Write(b[cut:])
	return strings.ToValidUTF8(out.String(), "")
}

// readTail reads at most limit bytes from the end of the file at path.
func readTail(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	var start int64
	if info.Size() > limit {
		start = info.Size() - limit
	}
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}
	return io.ReadAll(f)
}

func detail(err error) string {
	var g *GitError
	if errors.As(err, &g) {
		return err.Error() + ": " + g.Stderr
	}
	return err.Error()
}

// truncate caps s at n bytes from the start on a character boundary, replacing
// invalid UTF-8, since Firestore rejects a record holding a string that is not
// valid UTF-8. A non-positive n is clamped to zero, so for non-empty s the
// result is the ellipsis alone, three bytes over the cap.
func truncate(s string, n int) string { return truncateSide(s, n, false) }

// truncateTail is truncate keeping the end of s rather than the start.
func truncateTail(s string, n int) string { return truncateSide(s, n, true) }

func truncateSide(s string, n int, keepEnd bool) string {
	n = max(n, 0)
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= n {
		return s
	}
	if keepEnd {
		start := len(s) - n
		for start < len(s) && !utf8.RuneStart(s[start]) {
			start++
		}
		return "…" + s[start:]
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
