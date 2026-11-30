// Package dispatcher admits the tickets Linear delegates to the run queue and
// dispatches every run each poll's admission lets start.
package dispatcher

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// Issue is one Linear issue delegated to this agent.
type Issue struct {
	ID string
	// UUID is Linear's own id for the issue, which a mutation names it by.
	UUID     string
	URL      string
	Title    string
	Body     string
	Priority int
	Labels   []string
	// StateType, DelegatedTo, Project and Milestone are read only by the project
	// query: the Linear state type, the delegate's id, the project's name and the
	// phase the issue belongs to.
	StateType   string
	DelegatedTo string
	Project     string
	Milestone   Milestone
	// BlockedBy and Blocks are the ids of the issues Linear relates to this
	// one as blocking it and as blocked by it.
	BlockedBy []string
	Blocks    []string
	// BlockedByOpen names the blocked-by issues Linear still holds open — any
	// state type but completed or canceled, or one the reply did not carry,
	// which counts as open.
	BlockedByOpen []string
	// BlockerStates maps each BlockedByOpen id to its Linear state type, empty
	// when the reply did not carry one.
	BlockerStates map[string]string
}

// Refusal is why a delegated ticket was not admitted to the queue.
type Refusal string

const (
	RefusalSizeUnknown   Refusal = "size-unknown"
	RefusalAboveCeiling  Refusal = "size-above-ceiling"
	RefusalNoRepository  Refusal = "no-repository"
	RefusalNotAllowlist  Refusal = "repository-not-allowlisted"
	RefusalTicketInvalid Refusal = "ticket-invalid"
	// The model refusals are a ticket naming a model a run may not use.
	RefusalModelMalformed    Refusal = "model-malformed"
	RefusalReviewIsBuild     Refusal = "review-model-is-build-model"
	RefusalModelUnconfigured Refusal = "model-provider-unconfigured"
	RefusalModelNotOptedIn   Refusal = "model-per-token-not-opted-in"
	RefusalModelUnknownPlan  Refusal = "model-provider-not-a-plan"
)

// Rejection is the refusal kept against one ticket, with what made it.
type Rejection struct {
	Ticket string
	Reason Refusal
	Detail string
	At     time.Time
}

// Queued is one admitted run waiting to be dispatched.
type Queued struct {
	RunID  string
	Ticket runner.Ticket
	Repo   string
	// Private is whether Repo is a private repository, resolved once at
	// admission and carried on the run record from then on (FR-22, NFR-1):
	// its runner minutes count toward the cash ceiling; a public repo's
	// count as zero.
	Private   bool
	Priority  int
	BlockedBy []string
	Blocks    []string
	// Models are the models the ticket named, carried onto the run record.
	Models runner.ModelLabels
	At     time.Time
}

// Claim is the run a poll took off the queue.
type Claim struct {
	RunID    string
	Repo     string
	Priority int
	// Verdict is the provider plan's recorded verdict at claim time; empty when none is wired.
	Verdict providers.Verdict
	// Stage is the run's stage — plan or build; empty for a single-stage
	// claim, which plans inside its own job. Dispatch sends it as the
	// workflow's stage input only for the plan stage.
	Stage string
	// Attempt is the run's attempt the claim booked its reservation under, which the run settles it by.
	Attempt int
}

// Config is the boundary a poll admits inside: the repositories it may
// dispatch into, the ceilings FR-22 checks before claiming one, and the
// model every dispatched run starts with (run.yml's own workflow_dispatch
// default) — read here only to name its provider for AC4's halt check, not a
// new per-ticket configuration surface. The agent it acts for is the
// Source's own, which proves the token reads as that agent before any
// ticket is looked at.
type Config struct {
	Repos []string
	// ReposErr is why Repos could not be read; Repos is then empty.
	ReposErr error
	Budget   BudgetConfig
	Model    string
	// Plans are the plans the runner is configured to reach; a named model of
	// any other provider is refused.
	Plans []string
	// BuildCandidates are the models a claim may give a run whose ticket named
	// no build model; empty gives none, and every run builds on Model.
	BuildCandidates []string
	// PlanBudgets are the paid plans after Model's in the owner's order, whose
	// ceilings judge the build of a run its plan stage claimed on one of them.
	// A ceiling that binds never moves a run onto one.
	PlanBudgets []PaidPlan
	// Limits are the concurrency ceilings; a zero field takes its default.
	Limits Limits
	// Tuning is the concurrency rule's numbers; a zero field takes its default.
	Tuning Tuning
	// LastResortPlans are the plans' free models, each entry one plan's list,
	// which a budget deferral notice offers the owner to name on a ticket.
	LastResortPlans [][]string
	// TwoStage is whether an M or L run is planned before it is admitted to
	// build. Off by default; a run plans inside its own build job, and the
	// stage input the workflows carry goes unsent.
	TwoStage bool
	// DecisionTimeout is how long a run waits on an owner decision before it is
	// stopped as waiting-on-owner. Zero takes the default.
	DecisionTimeout time.Duration
	// DecisionMode is how a plan's decisions are settled. Empty takes guided.
	DecisionMode runner.DecisionMode
}

// PaidPlan is a paid plan after the default model's: the ceilings a run
// claimed on it is judged by and the models the run starts on there.
type PaidPlan struct {
	Plan   string
	Budget BudgetConfig
	Models runner.ModelLabels
}

// ProviderHalts reports whether repeated infra stops have halted dispatch to
// a provider (AC4), until an operator's runner enable-provider admits it
// again (AC5).
type ProviderHalts interface {
	Halted(ctx context.Context, provider string) (bool, error)
}

// ProviderVerdicts reports the owner's recorded verdict on a provider's plan.
type ProviderVerdicts interface {
	Verdict(ctx context.Context, provider string) (providers.Verdict, error)
}

// VerdictRecorder writes a claimed run's provider verdict onto its record.
type VerdictRecorder interface {
	RecordVerdict(ctx context.Context, runID string, verdict providers.Verdict) error
}

// ModelOverrides yields the models a ticket names in place of a run's defaults.
type ModelOverrides interface {
	Overrides(issue Issue) runner.ModelLabels
}

// ModelPlans reads the owner's plan record for a provider; ok is false when
// none is defined.
type ModelPlans interface {
	Plan(ctx context.Context, provider string) (plan providers.Plan, ok bool, err error)
}

// Deps are the tickets a poll reads and delegates, the queue it writes, the
// estimator and repository visibility it checks a claim's budget against, the
// provider halt state it checks before claiming (AC4), the workflow it
// dispatches, and where it reports.
type Deps struct {
	Source Source
	// TicketStates is Linear as a claim uses it: a claimed ticket is moved In
	// Progress, and an undone claim puts it back where it was.
	TicketStates TicketStates
	Queue        Queue
	Estimator    Estimator
	Visibility   RepoVisibility
	Providers    ProviderHalts
	// GoUsage is optional: left unset, admission holds nothing on the OpenCode
	// Go plan's live windows and logs goUsageNotRead.
	GoUsage   GoUsageReader
	Breaker   Breaker
	Phases    Phases
	PeakModes PeakModes
	OpenPRs   OpenPRCounter
	// PullRequests reads the merged run PRs the rewrite rate is measured from,
	// and Rewrites records each measurement on its run row and reads the samples
	// the rate is read over.
	PullRequests PullRequests
	Rewrites     Rewrites
	// Escapes records the auto-merged PR a later merge takes back or fixes; it is
	// required, as without it nothing latches.
	Escapes EscapeRecorder
	// Reverts traces main's first-parent chain to its first red commit and opens
	// the revert of that commit when it is an auto-merge.
	Reverts  MainReverts
	Workflow Workflow
	Logger   *slog.Logger
	Now      func() time.Time
	// Overrides yields the models a ticket names and ModelPlans is what they are
	// checked against; both are required, as an unchecked model could spend per token.
	Overrides  ModelOverrides
	ModelPlans ModelPlans
	Notices    Notices
	// OpenPoster is called only once a notice is claimed, so a missing destination never blocks dispatch.
	OpenPoster func(ctx context.Context) (Poster, error)
	// Plans is optional: left unset, no verdict is looked up.
	Plans ProviderVerdicts
	// ModelRecords is optional: left unset, a run whose ticket names no build
	// model builds on the default rather than on the cheapest one that has
	// passed the bar for its size.
	ModelRecords ModelRecords
	// Verdicts is optional: left unset, no verdict is written to the run.
	Verdicts VerdictRecorder
	// Reach is optional: left unset, no repository reachability is recorded.
	Reach ReachRecorder
	// Holds is optional: left unset, no hold is recorded.
	Holds HoldRecorder
	// LinearProjects lists the Linear projects the surface offers and
	// ProjectRecords is where each poll writes their names; both are optional,
	// and with either unset nothing is read or recorded.
	LinearProjects LinearProjects
	ProjectRecords ProjectNameRecorder
	// ProjectPhases is optional: left unset, no phase snapshot is written and no
	// start request is read.
	ProjectPhases ProjectPhaseDeps
	// Elicit asks the owner a decision in a run's Linear agent session, and
	// Decisions is the store's decision surface a poll reads and writes.
	Elicit    Elicitor
	Decisions Decisions
	// Checks records, on each run's row, the agent's head commit and the result
	// of its required checks.
	Checks ChecksDeps
	// RulesetMarks remembers the repositories whose rules were seen to require
	// the merge checks; it is required, as without it no drift is noticed.
	RulesetMarks RulesetMarks
}

// missing names the first dependency left unset, or "" when all are wired.
func (d Deps) missing() string {
	for _, dep := range []struct {
		name string
		set  bool
	}{
		{"Source", d.Source != nil},
		{"TicketStates", d.TicketStates != nil},
		{"Queue", d.Queue != nil},
		{"Estimator", d.Estimator != nil},
		{"Visibility", d.Visibility != nil},
		{"Providers", d.Providers != nil},
		{"Breaker", d.Breaker != nil},
		{"Phases", d.Phases != nil},
		{"PeakModes", d.PeakModes != nil},
		{"OpenPRs", d.OpenPRs != nil},
		{"PullRequests", d.PullRequests != nil},
		{"Rewrites", d.Rewrites != nil},
		{"Escapes", d.Escapes != nil},
		{"Reverts", d.Reverts != nil},
		{"Checks", d.Checks.ready()},
		{"RulesetMarks", d.RulesetMarks != nil},
		{"Workflow", d.Workflow != nil},
		{"Logger", d.Logger != nil},
		{"Now", d.Now != nil},
		{"Overrides", d.Overrides != nil},
		{"ModelPlans", d.ModelPlans != nil},
		{"Notices", d.Notices != nil},
		{"OpenPoster", d.OpenPoster != nil},
		{"Elicit", d.Elicit != nil},
		{"Decisions", d.Decisions != nil},
	} {
		if !dep.set {
			return dep.name
		}
	}
	return ""
}

// OpenPRCounter counts the open pull requests a repository holds that await the
// owner's review, the figure review WIP admission limits.
type OpenPRCounter interface {
	OpenReviewPRs(ctx context.Context, repo string) (int, error)
	// PullOpen reports whether pull request number in repo is still open.
	PullOpen(ctx context.Context, repo string, number int) (bool, error)
}

// Source yields the issues delegated to the configured agent, and proves the
// token reads as that agent.
type Source interface {
	Delegated(ctx context.Context) ([]Issue, error)
}

// Enqueuer writes a run record and queues it, failing with ErrAlreadyQueued
// when the ticket already has one. Exists reports whether a run record
// already exists for runID, so a caller can skip resolving anything the
// record would only need once, at creation, and whether that run was withdrawn
// for a closed ticket.
type Enqueuer interface {
	Enqueue(ctx context.Context, q Queued) error
	Exists(ctx context.Context, runID string) (exists, withdrawn bool, err error)
}

// TicketStates is Linear as a poll uses it: the state types of the tickets runs
// wait on, which a ticket closed while its run was queued is withdrawn by, and
// the moves a claim makes — the ticket a claimed run builds shows In Progress
// while the run holds it, and shows what it showed before the claim once that
// claim is undone.
type TicketStates interface {
	// TicketStateTypes returns the Linear state type of each named ticket,
	// keyed by identifier. A ticket Linear does not return is absent.
	TicketStateTypes(ctx context.Context, tickets []string) (map[string]string, error)
	// StartTicket sets the ticket In Progress and reports the state it held
	// before, empty when the claim moved none.
	StartTicket(ctx context.Context, ticketID string) (string, error)
	// RestoreTicket returns the ticket to the state it held before its claim.
	RestoreTicket(ctx context.Context, ticketID, stateID string) error
}

// Candidater lists queued runs a poll may claim, in Linear priority order
// (adr/0003).
type Candidater interface {
	Candidates(ctx context.Context) ([]Candidate, error)
}

// Reprioritizer sets the priority rank of a queued or planned run, reporting
// whether the run is in such a state; a run in any other state keeps its rank.
// A rank the run already holds is not written.
type Reprioritizer interface {
	UpdateQueuedPriority(ctx context.Context, runID string, rank int) (bool, error)
}

// TicketRefresher sets a queued run's ticket text, size, front-end flag and
// blockers to the issue's, returning the names of the fields it changed. A run
// that is not queued, or already holds a plan, keeps its ticket.
type TicketRefresher interface {
	RefreshQueuedTicket(ctx context.Context, q Queued) ([]string, error)
}

// RetriedModeler carries the models a ticket names now onto a run the owner
// retried, while that attempt waits to be claimed: a retry is the same row, so
// admission never reads its labels again. Each reports whether it applied; a run
// that is not a retry waiting to be claimed is left untouched.
type RetriedModeler interface {
	// RetryAwaitingClaim reports whether the run is an owner's retry waiting to be claimed.
	RetryAwaitingClaim(ctx context.Context, runID string) (bool, error)
	// RefreshRetriedModels sets the run's named models to m, keeping the build
	// model a claim chose where m names none, and returns the labels the run
	// now holds.
	RefreshRetriedModels(ctx context.Context, runID string, m runner.ModelLabels) (runner.ModelLabels, bool, error)
	// ClearChosenModel drops the build model a claim chose for a retry waiting
	// to be claimed, reporting whether it held one.
	ClearChosenModel(ctx context.Context, runID string) (bool, error)
	// StopRetried ends the attempt on reason, so a refused model never reaches a claim.
	StopRetried(ctx context.Context, runID string, reason runner.StopReason, detail string, at time.Time) (bool, error)
}

// Claimer attempts to admit a candidate and claim it, atomically with every
// other poll that might race it (adr/0003); Release returns a claimed run
// whose dispatch never reached GitHub.
//
// TryClaim reports (true, "", nil) once runID is claimed and its reservation
// booked; (false, "", nil) when another poll already claimed the row first, or
// when the row was found to have ended without a claim and is settled to
// claimed instead — neither is an admission matter, so nothing is deferred; and
// (false, <binding>, nil) when Admit withholds it, naming the first condition
// that does.
type Claimer interface {
	TryClaim(ctx context.Context, runID string, at time.Time, cfg BudgetConfig, facts Facts, res Reservation) (ok bool, binding string, err error)
	Release(ctx context.Context, runID string, at time.Time) error
}

// Rejector records why a delegated ticket was not admitted.
type Rejector interface {
	Reject(ctx context.Context, r Rejection) error
}

// TicketStateRecorder records the state a claimed ticket held, which the claim's
// own undo restores it to.
type TicketStateRecorder interface {
	RecordTicketState(ctx context.Context, runID, stateID string) error
}

// TicketChanger compares each ticket's current description with the copy its
// run was claimed with, recording on the run that it changed and when.
type TicketChanger interface {
	// RecordTicketChanges records each in-flight run whose ticket description
	// differs from the copy it was claimed with, reporting the runs it stamped
	// this call so a caller logs each once. A run whose ticket still matches, or
	// whose PR has opened, is left alone; a later edit refreshes the stored text,
	// and a ticket that matches its copy again clears the stamp.
	RecordTicketChanges(ctx context.Context, tickets map[string]string, at time.Time) ([]string, error)
}

// Withdrawer withdraws the runs still waiting for a claim whose ticket closed
// before a poll could claim them.
type Withdrawer interface {
	// UnclaimedTickets returns the ticket of every run waiting for a claim: the
	// queued and the planned.
	UnclaimedTickets(ctx context.Context) ([]string, error)
	// WithdrawRuns withdraws the named tickets' runs while they still wait for a
	// claim, recording each reason and at on its row, and returns how many it
	// withdrew. A run claimed, waiting or settled since the poll read it is left
	// as it is.
	WithdrawRuns(ctx context.Context, reasons map[string]string, at time.Time) (int, error)
	// RequeueReopened returns a withdrawn run to the queue for a ticket
	// delegated and open again, and reports whether it did; a run no longer
	// withdrawn is left as it is.
	RequeueReopened(ctx context.Context, runID string, at time.Time) (bool, error)
}

// Queue is the run store as a poll uses it.
type Queue interface {
	Enqueuer
	Candidater
	Reprioritizer
	TicketRefresher
	RetriedModeler
	Claimer
	Rejector
	Spender
	Sweeper
	StuckReader
	TicketStateRecorder
	TicketChanger
	TransientRequeuer
	Withdrawer
	// SettledHistory reads the settled run history at or after since: the one
	// read a poll's budget ceilings are summed from, whatever it walks (AC1).
	SettledHistory(ctx context.Context, since time.Time) (SettledHistory, error)
}

// Workflow starts one run in its target repository.
type Workflow interface {
	Dispatch(ctx context.Context, c Claim) error
}

// ErrAlreadyQueued reports a ticket the queue already holds, which every poll
// after the first that enqueued it is expected to hit.
var ErrAlreadyQueued = errors.New("run is already queued")

// ErrDelegateMismatch reports a poll whose token reads as a Linear agent other
// than the configured delegate, so nothing it read may be acted on.
var ErrDelegateMismatch = errors.New("Linear delegate mismatch")

// Result is what one poll found delegated, what it admitted, and what it
// dispatched.
type Result struct {
	Seen       int
	Enqueued   []string
	Rejections []Rejection
	// Deferrals is every candidate a ceiling or condition withheld this poll,
	// in the order admission walked them (FR-22). Reconsidered next poll.
	Deferrals []Deferral
	// Dispatched is the id of every run this poll claimed and started.
	Dispatched []string

	// Reach is whether each listed repository's open PRs could be read this poll.
	Reach []RepoReach

	// issues is what the poll read from Linear, kept for the stuck check.
	issues []Issue
	// unchecked is every owner's retry whose ticket's models could not be
	// checked this poll, which the claim walk holds rather than claim on the
	// models the run held before.
	unchecked map[string]bool
}

// Poll admits every issue still delegated, records each in-flight run whose
// ticket description changed since it was claimed, then returns the runs that
// stopped on a known transient fault to the queue, withdraws the waiting runs
// whose ticket Linear closed, and walks the queue in priority order claiming
// every run Admit lets start, abandons the claims that outlived
// their window, measures the merges that landed since the last poll, raises a
// notice for each run stuck past its limit and for each listed repository whose
// branch rules stopped requiring the merge checks, records whether each listed
// repository could be read and the names of the Linear projects an added one may
// be picked from, and posts the notices waiting, whatever the rest of the poll
// did.
// A ticket the queue already holds is left alone; a candidate a condition
// withholds is deferred, not rejected, and reconsidered next poll; and a run
// whose dispatch fails is released rather than left claimed, so the next
// poll considers it again.
func Poll(ctx context.Context, d Deps, c Config) (Result, error) {
	if name := d.missing(); name != "" {
		return Result{}, fmt.Errorf("dispatcher dependency %s is not set", name)
	}
	res, err := poll(ctx, d, c)
	start := d.Now()
	recordProjectNames(ctx, d)
	LogPhase(d.Logger, "projectNames", start, d.Now())
	start = d.Now()
	sweepErr := sweepAbandoned(ctx, d)
	LogPhase(d.Logger, "sweep", start, d.Now())
	start = d.Now()
	rewriteErr := measureRewrites(ctx, d, c)
	LogPhase(d.Logger, "rewrite", start, d.Now())
	start = d.Now()
	checksCtx, cancelChecks := context.WithTimeout(ctx, checksTimeout)
	checksErr := settleChecks(checksCtx, d)
	cancelChecks()
	LogPhase(d.Logger, "checks", start, d.Now())
	start = d.Now()
	rulesetCtx, cancelRuleset := context.WithTimeout(ctx, rulesetTimeout)
	rulesetErr := noticeRulesetDrift(rulesetCtx, d, c.Repos)
	cancelRuleset()
	LogPhase(d.Logger, "ruleset", start, d.Now())
	start = d.Now()
	decideErr := postDecisions(ctx, d, c)
	LogPhase(d.Logger, "decisions", start, d.Now())
	start = d.Now()
	stuckErr := noticeStuck(ctx, d, res.issues)
	LogPhase(d.Logger, "stuck", start, d.Now())
	start = d.Now()
	noticeErr := postNotices(ctx, d)
	LogPhase(d.Logger, "notices", start, d.Now())
	return res, errors.Join(err, sweepErr, rewriteErr, checksErr, rulesetErr, decideErr, stuckErr, noticeErr)
}

// LogPhase logs how long one phase of a poll took, so a slow poll can be traced
// to the call it waited on.
func LogPhase(logger *slog.Logger, phase string, start, end time.Time) {
	logger.Info("pollPhase", "phase", phase, "ms", end.Sub(start).Milliseconds())
}

// recordTicketChanges compares each delegated ticket's description with the copy
// its run was claimed with, logging every run the comparison stamped. A read
// that fails changes nothing and never fails the poll: the comparison is a
// report, and the dispatch it runs beside must still happen.
func recordTicketChanges(ctx context.Context, d Deps, issues []Issue) {
	descriptions := make(map[string]string, len(issues))
	for _, issue := range issues {
		descriptions[issue.ID] = issue.Body
	}
	changed, err := d.Queue.RecordTicketChanges(ctx, descriptions, d.Now())
	if err != nil {
		d.Logger.Warn("ticketChangesUnread", "err", err.Error())
	}
	for _, runID := range changed {
		d.Logger.Info("ticketChangedMidRun", "run", runID)
	}
}

func poll(ctx context.Context, d Deps, c Config) (Result, error) {
	// One loader for the whole poll: the claim walk and the delegation share it,
	// so the settled run history is read once whichever of them reaches for it
	// first, and neither reads it at all unless something needs it (AC1, AC5).
	history := newHistoryLoader(ctx, d.Queue, c.historySince(d.Now()))
	start := d.Now()
	issues, err := d.Source.Delegated(ctx)
	if err != nil {
		return Result{}, err
	}
	LogPhase(d.Logger, "delegated", start, d.Now())
	res := Result{Seen: len(issues), issues: issues}
	start = d.Now()
	recordTicketChanges(ctx, d, issues)
	LogPhase(d.Logger, "ticketChange", start, d.Now())
	listed := allowlistRead(d, c)
	start = d.Now()
	if listed {
		for _, issue := range issues {
			admitErr := admit(ctx, d, c, issue, &res)
			if admitErr != nil {
				return res, admitErr
			}
		}
	}
	LogPhase(d.Logger, "admit", start, d.Now())
	relations := make(map[string]Relations, len(issues))
	links := make(map[string]string, len(issues))
	for _, issue := range issues {
		relations[issue.ID] = Relations{
			Known: true, BlockedBy: issue.BlockedBy, Blocks: issue.Blocks, BlockedByOpen: issue.BlockedByOpen,
		}
		links[issue.ID] = issue.URL
	}
	// A run that stopped on a known transient fault returns to the queue ahead
	// of the claim walk, so the retry it earns is claimed by this same poll
	// rather than waiting for the next one.
	start = d.Now()
	requeueErr := requeueStopped(ctx, d)
	LogPhase(d.Logger, "requeue", start, d.Now())
	// A run whose ticket closed while it waited is withdrawn before the claim
	// walk, so this poll cannot take it.
	start = d.Now()
	withdrawClosed(ctx, d)
	LogPhase(d.Logger, "withdraw", start, d.Now())
	start = d.Now()
	var prs openPRCount
	if listed {
		prs, res.Reach = countOpenPRs(ctx, d, c.Repos)
	}
	LogPhase(d.Logger, "openPRs", start, d.Now())
	start = d.Now()
	var claims []Claim
	var claimErr error
	if listed {
		claims, claimErr = admitClaims(ctx, d, c, relations, links, &res, history, prs)
	}
	LogPhase(d.Logger, "claim", start, d.Now())
	start = d.Now()
	recordReach(ctx, d, res.Reach)
	LogPhase(d.Logger, "reach", start, d.Now())
	start = d.Now()
	if listed {
		pollProjects(ctx, d, res.Reach)
	}
	LogPhase(d.Logger, "projects", start, d.Now())
	phaseErrs := []error{requeueErr, claimErr}
	start = d.Now()
	for _, claim := range claims {
		startTicket(ctx, d, claim)
		if err := dispatch(ctx, d, claim); err != nil {
			phaseErrs = append(phaseErrs, err)
			continue
		}
		res.Dispatched = append(res.Dispatched, claim.RunID)
	}
	LogPhase(d.Logger, "dispatch", start, d.Now())
	if err := errors.Join(phaseErrs...); err != nil {
		return res, err
	}
	d.Logger.Info("pollComplete", "seen", res.Seen, "enqueued", len(res.Enqueued),
		"rejected", len(res.Rejections), "deferred", len(res.Deferrals), "dispatched", len(res.Dispatched))
	return res, nil
}

// admit queues one issue or records the refusal against it, adding what it did
// to res. A queue error is returned as the queue wrote it: the store already
// names the run, the ticket and the reason, and saying it twice reads as a
// different failure. The repository's visibility is resolved once, at
// creation, and carried on the run record from then on (FR-22) — Exists skips
// that resolution for a ticket already queued, rather than re-checking it on
// every poll the ticket remains undispatched. A ticket already queued has its
// rank, and while the run is still queued its text, size and blockers, refreshed
// from the issue instead, and a failed refresh is logged and leaves the poll
// running. The models a ticket names are checked at the same point, for the same
// reason.
//
// A visibility-check or model-lookup failure aborts only this ticket's
// admission, never the poll: an issue not yet enqueued is seen again next poll
// (Delegated still returns it), so nothing is lost, and one flaky check must not
// withhold every other delegated ticket's admission or the ready dispatch that
// follows it.
func admit(ctx context.Context, d Deps, c Config, issue Issue, res *Result) error {
	q, rej := build(issue, c, d.Now())
	if rej.Reason != "" {
		return refuse(ctx, d, rej, res)
	}
	exists, withdrawn, err := d.Queue.Exists(ctx, q.RunID)
	if err != nil {
		return err
	}
	if exists {
		if err := requeueReopened(ctx, d, q, withdrawn); err != nil {
			return err
		}
		if _, err := d.Queue.UpdateQueuedPriority(ctx, q.RunID, q.Priority); err != nil {
			d.Logger.Warn("priorityRefreshFailed", "run", q.RunID, "priority", q.Priority, "err", err.Error())
		}
		if _, err := d.Queue.RefreshQueuedTicket(ctx, q); err != nil {
			d.Logger.Warn("ticketRefreshFailed", "run", q.RunID, "err", err.Error())
		}
		return refreshRetriedModels(ctx, d, c, issue, q.RunID, res)
	}
	q.Models = d.Overrides.Overrides(issue)
	reason, detail, err := checkModels(ctx, d.ModelPlans, q.Models, c.Model, c.Plans)
	if err != nil {
		// A failed read is neither a refusal nor an admission: the ticket is
		// seen again next poll, and admitting it unchecked would let a per-token
		// model through.
		d.Logger.Info("modelConfigLookupFailed", "run", q.RunID, "err", err.Error())
		return nil
	}
	if reason != "" {
		return refuse(ctx, d, rejection(issue, reason, detail, d.Now()), res)
	}
	private, err := d.Visibility.Private(ctx, q.Repo)
	if err != nil {
		d.Logger.Info("visibilityCheckFailed", "run", q.RunID, "repo", q.Repo, "err", err.Error())
		return nil
	}
	q.Private = private
	switch err := d.Queue.Enqueue(ctx, q); {
	case errors.Is(err, ErrAlreadyQueued):
		d.Logger.Info("ticketAlreadyQueued", "run", q.RunID, "repo", q.Repo, "priority", q.Priority)
	case err != nil:
		return err
	default:
		d.Logger.Info("ticketEnqueued", "run", q.RunID, "repo", q.Repo, "size", q.Ticket.Size, "sized_by", q.Ticket.SizedBy, "priority", q.Priority)
		res.Enqueued = append(res.Enqueued, q.RunID)
	}
	return nil
}

// refreshRetriedModels gives a retried run waiting to be claimed the models its
// ticket names now, checked as admission checks them; any other run's plans are
// not read again. Where the ticket names no build model, the one an earlier claim
// chose stays, even for a size the ticket has since changed, as a retry keeps
// its first claim's model; it is checked too, and one admission refuses is
// cleared so the claim chooses again. A refusal of the ticket's own models ends that attempt
// and is recorded against the ticket as admission records one; the owner fixes
// the label and retries again. A failed plan read leaves the run's models as they
// were and holds the run from this poll's claim walk, so it never starts on a
// model its ticket may no longer name; the next poll checks it again.
func refreshRetriedModels(ctx context.Context, d Deps, c Config, issue Issue, runID string, res *Result) error {
	retried, err := d.Queue.RetryAwaitingClaim(ctx, runID)
	if err != nil || !retried {
		return err
	}
	models := d.Overrides.Overrides(issue)
	reason, detail, err := checkModels(ctx, d.ModelPlans, models, c.Model, c.Plans)
	if err != nil {
		d.Logger.Warn("retriedModelsUnchecked", "run", runID, "err", err.Error())
		if res.unchecked == nil {
			res.unchecked = map[string]bool{}
		}
		res.unchecked[runID] = true
		return nil
	}
	if reason != "" {
		stopped, err := d.Queue.StopRetried(ctx, runID, runner.StopModelRefused, string(reason)+": "+detail, d.Now())
		if err != nil || !stopped {
			return err
		}
		return refuse(ctx, d, rejection(issue, reason, detail, d.Now()), res)
	}
	effective, changed, err := d.Queue.RefreshRetriedModels(ctx, runID, models)
	if err != nil {
		return err
	}
	if changed {
		d.Logger.Info("retriedModelsRefreshed", "run", runID, "build", effective.Build)
	}
	if models.Build != "" || effective.Build == "" {
		return nil
	}
	// The build model an earlier claim chose is checked as a named one would be;
	// one admission now refuses is dropped, so this claim chooses again.
	reason, detail, err = checkModels(ctx, d.ModelPlans, effective, c.Model, c.Plans)
	if err != nil {
		d.Logger.Warn("retriedModelsUnchecked", "run", runID, "err", err.Error())
		if res.unchecked == nil {
			res.unchecked = map[string]bool{}
		}
		res.unchecked[runID] = true
		return nil
	}
	if reason == "" {
		return nil
	}
	cleared, err := d.Queue.ClearChosenModel(ctx, runID)
	if cleared {
		d.Logger.Info("chosenModelCleared", "run", runID, "model", effective.Build, "reason", string(reason), "detail", detail)
	}
	return err
}

// refuse records the refusal against its ticket.
func refuse(ctx context.Context, d Deps, r Rejection, res *Result) error {
	if err := d.Queue.Reject(ctx, r); err != nil {
		return err
	}
	d.Logger.Warn("ticketRefused", "ticket", r.Ticket, "reason", string(r.Reason), "detail", r.Detail)
	res.Rejections = append(res.Rejections, r)
	return nil
}

// claimStage is the stage a claim for cand dispatches with. A run whose plan
// stage has recorded a plan claims its build; an unplanned M or L claims its
// plan stage when two-stage dispatch is on; and an S run — which is never
// plan-staged — claims single-stage.
func claimStage(cand Candidate, twoStage bool) string {
	if !twoStage {
		return ""
	}
	if cand.Stage == StageBuild {
		return StageBuild
	}
	if cand.Size == "S" {
		return ""
	}
	return StagePlan
}

// admitClaims walks the queue in priority order, claiming every candidate
// Admit lets start and recording each one it withholds as a deferral naming
// the condition that bound it.
//
// On an error it returns the claims already booked beside it, so the caller can
// dispatch or release them. The breaker and the owner's paused projects are the
// poll's own, read once before this walk (an unreadable set holds every
// repository), and so is the open-PR count across the allowlist; the provider
// halt and the verdict are keyed off each candidate's own plan. A breaker
// that cannot be read holds the walk as a tripped one would, and a budget
// ceiling raises at most one notice. A candidate a ceiling withholds is held
// on the plan it would run on, never moved to another plan or a free model. A
// candidate held for peak hours is no ceiling's, so it is not noticed.
//
// The settled run history is read at most once for the whole walk, the first
// time a candidate reaches its budget ceilings, and an estimate once per size
// rather than once per candidate: a backlog costs the poll one read of the
// history and one estimate of each size it holds, however many candidates are
// queued (AC1), and a walk whose candidates a non-budget limit withholds reads
// no history at all (AC5). The OpenCode Go plan's live usage is read at most
// once too, and only when a candidate's tier is that plan.
func admitClaims(ctx context.Context, d Deps, c Config, relations map[string]Relations, links map[string]string, res *Result, history HistoryLoader, prs openPRCount) ([]Claim, error) {
	candidates, err := d.Queue.Candidates(ctx)
	if err != nil {
		return nil, err
	}
	tripped := breakerTripped(ctx, d)
	paused := readPaused(ctx, d)
	limits := c.Limits.OrDefault()
	var mode PeakMode
	if len(candidates) > 0 {
		mode = readPeakMode(ctx, d)
	}
	// A size's estimate is the poll's, not the candidate's: one estimator read
	// per size, however many candidates of that size the walk considers.
	type sizeEstimate struct {
		est Estimate
		err error
	}
	estimated := map[string]sizeEstimate{}
	estimateOf := func(size string) (Estimate, error) {
		if v, ok := estimated[size]; ok {
			return v.est, v.err
		}
		est, err := d.Estimator.Estimate(ctx, size)
		estimated[size] = sizeEstimate{est: est, err: err}
		return est, err
	}
	planned := map[string]sizeEstimate{}
	planEstimateOf := func(size string) (Estimate, error) {
		if v, ok := planned[size]; ok {
			return v.est, v.err
		}
		est, err := d.Estimator.EstimatePlan(ctx, size)
		planned[size] = sizeEstimate{est: est, err: err}
		return est, err
	}
	// The halt, the verdict and the private opt-in are read lazily and once per
	// plan, since a candidate is judged by the plan its own model names.
	halts := map[string]bool{}
	halted := func(plan string) bool {
		if v, ok := halts[plan]; ok {
			return v
		}
		v := providerHalted(ctx, d, plan)
		halts[plan] = v
		return v
	}
	verdicts := map[string]providers.Verdict{}
	verdictOf := func(plan string) providers.Verdict {
		if v, ok := verdicts[plan]; ok {
			return v
		}
		v := lookupVerdict(ctx, d, plan)
		verdicts[plan] = v
		return v
	}
	optIns := map[string]bool{}
	privateOptIn := func(plan string) bool {
		if v, ok := optIns[plan]; ok {
			return v
		}
		v := lookupPrivateOptIn(ctx, d, plan)
		optIns[plan] = v
		return v
	}
	// The plan's live usage is read at most once in the walk, and only when a
	// candidate's own tier is that plan.
	goUsageHeld := newGoUsageHold(ctx, d)
	chooser := newModelChooser(ctx, d, c)
	var claims []Claim
	noticed := map[string]bool{}
	for _, cand := range candidates {
		if res.unchecked[cand.RunID] {
			d.Logger.Info("runDeferred", "run", cand.RunID, "ceiling", ConditionModelsUnchecked)
			res.Deferrals = append(res.Deferrals, Deferral{RunID: cand.RunID, Ceiling: ConditionModelsUnchecked, At: d.Now()})
			continue
		}
		stage := claimStage(cand, c.TwoStage)
		est, err := estimateOf(cand.Size)
		if err != nil {
			// A failed estimate withholds only this candidate, not the whole
			// walk: the next poll re-reads the same candidates in the same
			// order, so nothing is lost, and one flaky estimate must not
			// block a lower-priority candidate whose own estimate would
			// have succeeded.
			d.Logger.Info("estimateFailed", "run", cand.RunID, "size", cand.Size, "err", err.Error())
			res.Deferrals = append(res.Deferrals, Deferral{RunID: cand.RunID, Ceiling: ConditionEstimateFailed, At: d.Now()})
			recordHold(ctx, d, cand, ConditionEstimateFailed, c.Budget)
			continue
		}
		if stage == StagePlan {
			// A plan stage's reservation is estimated from settled plan
			// phases rather than from whole runs.
			est, err = planEstimateOf(cand.Size)
			if err != nil {
				d.Logger.Info("planEstimateFailed", "run", cand.RunID, "size", cand.Size, "err", err.Error())
				res.Deferrals = append(res.Deferrals, Deferral{RunID: cand.RunID, Ceiling: ConditionEstimateFailed, At: d.Now()})
				recordHold(ctx, d, cand, ConditionEstimateFailed, c.Budget)
				continue
			}
		}
		reservation := Reservation{ProviderCost: est.ProviderCost, Stage: stage, Files: cand.PlanFiles}
		if cand.Private {
			reservation.RunnerMinutes = est.Minutes
		}
		choice := chooser.choose(cand, stage, d.Now())
		if choice.model != "" {
			cand.Model, reservation.ChosenModel = choice.model, choice.model
		}
		reservation.ModelReason, reservation.RatesVersion = choice.reason, choice.ratesVersion
		tier := c.tierOf(cand, stage)
		budget, candModel := tier.budget, tier.model
		if budget.ProviderFree {
			reservation.ProviderCost = 0
		}
		candPlan := runner.Provider(candModel)
		if cand.Private && slices.ContainsFunc(c.namedFreeModels(cand), func(m string) bool { return !privateOptIn(runner.Provider(m)) }) {
			d.Logger.Info("runDeferred", "run", cand.RunID, "ceiling", ConditionPrivateOptIn)
			res.Deferrals = append(res.Deferrals, Deferral{RunID: cand.RunID, Ceiling: ConditionPrivateOptIn, At: d.Now()})
			recordHold(ctx, d, cand, ConditionPrivateOptIn, budget)
			continue
		}
		var (
			goWindow GoUsageWindow
			goSpent  bool
			goHeld   string
		)
		if tier.plan == GoUsagePlan {
			goWindow, goSpent = goUsageHeld(d.Now())
		}
		if goSpent {
			goHeld = goWindow.Binding()
		}
		facts := Facts{Limits: limits, Tuning: c.Tuning.OrDefault(), History: history, ProviderHalted: halted(candPlan), BreakerTripped: tripped,
			OpenPRs: reviewWIPFor(ctx, d, cand, prs), OpenPRsKnown: prs.known, Relations: relations[cand.RunID], Model: candModel,
			PeakHeld: PeakHeld(mode, candModel, d.Now(), est.Minutes), DecisionMode: c.DecisionMode, GoUsageHeld: goHeld,
			OwnerPaused: paused.holds(cand.Repo) && stage != StageBuild}
		claimVerdict := verdictOf(candPlan)
		ok, binding, err := d.Queue.TryClaim(ctx, cand.RunID, d.Now(), budget, facts, reservation)
		if err != nil {
			return claims, err
		}
		if ok {
			claims = append(claims, Claim{RunID: cand.RunID, Repo: cand.Repo, Priority: cand.Priority, Verdict: claimVerdict, Stage: stage, Attempt: cand.Attempt})
			continue
		}
		if binding == "" {
			// Another poll already claimed this row: not an admission matter.
			continue
		}
		ceiling, attrs := goUsageDeferral(binding, goWindow, goSpent)
		d.Logger.Info("runDeferred", append([]any{"run", cand.RunID, "ceiling", ceiling}, attrs...)...)
		res.Deferrals = append(res.Deferrals, Deferral{RunID: cand.RunID, Ceiling: ceiling, At: d.Now()})
		recordHold(ctx, d, cand, binding, budget)
		if !noticed[binding] {
			choices := deferralChoices(budget, binding, tier.plan, c.LastResortPlans)
			noticed[binding] = noticeDeferral(ctx, d, budget, facts.Model, reservation, binding, links[cand.RunID], choices, history)
		}
	}
	if len(candidates) > 0 && len(res.Deferrals) == len(candidates) {
		d.Logger.Info("everyCandidateDeferred", "candidates", len(candidates))
	}
	return claims, nil
}

// allowlistRead reports whether the poll has an allowlist to admit against. An
// unreadable or empty one fails closed and says why: a refusal is permanent, so
// admitting against nothing would refuse every delegated ticket over one failed
// read, and an empty list counts open PRs as a known zero.
func allowlistRead(d Deps, c Config) bool {
	switch {
	case len(c.Repos) > 0:
		return true
	case c.ReposErr != nil:
		d.Logger.Warn("allowlistUnreadable", "err", c.ReposErr.Error())
	default:
		d.Logger.Warn("allowlistEmpty")
	}
	return false
}

// breakerTripped reads the breaker the way admission does: one that cannot be
// read holds as a tripped one would.
func breakerTripped(ctx context.Context, d Deps) bool {
	tripped, err := d.Breaker.Tripped(ctx)
	if err != nil {
		d.Logger.Warn("breakerCheckFailed", "err", err.Error())
		return true
	}
	return tripped
}

// readPaused reads the owner's paused projects the way the breaker is read: a
// read that fails holds every repository, since which are paused is unknown.
func readPaused(ctx context.Context, d Deps) pausedSet {
	repos, err := d.Phases.Paused(ctx)
	if err != nil {
		d.Logger.Warn("phaseCheckFailed", "err", err.Error())
		return pausedSet{all: true}
	}
	return pausedSet{repos: repos}
}

// providerHalted reads plan's halt the way admission does: a read that fails
// is logged and reads as not halted.
func providerHalted(ctx context.Context, d Deps, plan string) bool {
	v, err := d.Providers.Halted(ctx, plan)
	if err != nil {
		d.Logger.Info("providerHaltCheckFailed", "provider", plan, "err", err.Error())
		return false
	}
	return v
}

// claimTier is what a claim is judged on: the budget, the plan whose ceilings
// or free tier that budget is, and the build model.
type claimTier struct {
	budget BudgetConfig
	plan   string
	model  string
}

// tierOf is the tier cand's claim at stage is judged on. A ticket that names a
// free model is judged on the free tier at either stage. A build-stage claim
// keeps the tier its plan stage claimed, so the run is bound by one plan's
// ceilings throughout; one whose plan is unknown to this configuration, or
// recorded none, keeps the default plan's.
func (c Config) tierOf(cand Candidate, stage string) claimTier {
	if c.namedFree(cand) {
		return claimTier{budget: c.Budget.lastResort(), plan: runner.Provider(cand.Model), model: cand.Model}
	}
	if stage == StageBuild {
		for _, p := range c.PlanBudgets {
			if p.Plan == cand.Plan {
				return claimTier{budget: p.Budget, plan: p.Plan, model: cmp.Or(cand.Model, p.Models.Build)}
			}
		}
	}
	return claimTier{budget: c.Budget, plan: runner.Provider(c.Model), model: cmp.Or(cand.Model, c.Model)}
}

// namedFree reports whether every model cand's run will use is one of a
// configured plan's free models: the build model its ticket named, the review
// model it named or the default review models, and, for a run that plans, the
// plan models it named or the default plan model.
func (c Config) namedFree(cand Candidate) bool {
	if cand.Model == "" {
		return false
	}
	models := []string{cand.Model}
	if cand.ReviewModel != "" {
		models = append(models, cand.ReviewModel)
	} else {
		models = append(models, runner.DefaultReviewModels()...)
	}
	if cand.Size != "S" {
		if len(cand.PlanModels) > 0 {
			models = append(models, cand.PlanModels...)
		} else {
			models = append(models, runner.DefaultPlanModel())
		}
	}
	return !slices.ContainsFunc(models, func(m string) bool { return !c.isFree(m) })
}

// namedFreeModels are the models cand's ticket named that are a configured
// plan's free models.
func (c Config) namedFreeModels(cand Candidate) []string {
	named := append([]string{cand.Model, cand.ReviewModel}, cand.PlanModels...)
	return slices.DeleteFunc(named, func(m string) bool { return m == "" || !c.isFree(m) })
}

// isFree reports whether model is one of a configured plan's free models.
func (c Config) isFree(model string) bool {
	return slices.ContainsFunc(c.LastResortPlans, func(models []string) bool { return slices.Contains(models, model) })
}

// lookupPrivateOptIn reads whether the owner has opted private repositories in
// to plan's free tier. A failed read is logged and reads as no opt-in, so a
// private candidate is held rather than run unconsented.
func lookupPrivateOptIn(ctx context.Context, d Deps, plan string) bool {
	p, _, err := d.ModelPlans.Plan(ctx, plan)
	if err != nil {
		d.Logger.Info("privateOptInLookupFailed", "provider", plan, "err", err.Error())
		return false
	}
	return p.PrivateOptIn
}

// lookupVerdict reads provider's recorded verdict. A failed read is logged and
// reported as unknown rather than blocking the run: the verdict informs the
// owner and never gates dispatch.
func lookupVerdict(ctx context.Context, d Deps, provider string) providers.Verdict {
	if d.Plans == nil {
		return ""
	}
	verdict, err := d.Plans.Verdict(ctx, provider)
	if err != nil {
		d.Logger.Info("providerVerdictLookupFailed", "provider", provider, "err", err.Error())
		return providers.VerdictUnknown
	}
	return verdict
}

// recordVerdict writes the claim's verdict onto its run record. A failed write
// is logged and never blocks the dispatch.
func recordVerdict(ctx context.Context, d Deps, claim Claim) {
	if d.Verdicts == nil || claim.Verdict == "" {
		return
	}
	if err := d.Verdicts.RecordVerdict(ctx, claim.RunID, claim.Verdict); err != nil {
		d.Logger.Warn("verdictRecordFailed", "run", claim.RunID, "err", err.Error())
	}
}

// openPRCount is the open PR count across the allowlist, and whether
// every read behind it succeeded.
type openPRCount struct {
	count int
	known bool
}

// countOpenPRs reads every listed repository, continuing past a failed read so
// each one's reachability is known, and returns the count admission sees (known
// only when every read succeeded) with one RepoReach per repository.
func countOpenPRs(ctx context.Context, d Deps, repos []string) (openPRCount, []RepoReach) {
	total := 0
	known := true
	checkedAt := d.Now()
	reaches := make([]RepoReach, 0, len(repos))
	for _, repo := range repos {
		n, err := d.OpenPRs.OpenReviewPRs(ctx, repo)
		reaches = append(reaches, classifyReach(repo, err, checkedAt))
		if err != nil {
			d.Logger.Info("openPRCountFailed", "repo", repo, "err", err.Error())
			known = false
			continue
		}
		total += n
	}
	if !known {
		return openPRCount{}, reaches
	}
	return openPRCount{count: total, known: true}, reaches
}

// recordReach writes each repository's reachability. A failed write is logged
// and never stops the poll or refuses a ticket.
func recordReach(ctx context.Context, d Deps, reaches []RepoReach) {
	if d.Reach == nil || len(reaches) == 0 {
		return
	}
	if err := d.Reach.RecordReach(ctx, reaches); err != nil {
		d.Logger.Warn("reachRecordFailed", "repos", len(reaches), "err", err.Error())
	}
}

// reviewWIPFor is the open PR count a candidate is admitted against. The
// PR a run supersedes is its own predecessor and closes when the replacement
// opens its PR, so while it is open it does not hold the replacement back. A
// state that cannot be read leaves the count whole, which holds the run, and a
// count of zero (none open, or not known) has nothing to take it from.
func reviewWIPFor(ctx context.Context, d Deps, cand Candidate, prs openPRCount) int {
	if cand.SupersededPR <= 0 || prs.count == 0 {
		return prs.count
	}
	open, err := d.OpenPRs.PullOpen(ctx, cand.Repo, cand.SupersededPR)
	if err != nil {
		d.Logger.Info("supersededPRStateUnread", "run", cand.RunID, "pr", cand.SupersededPR, "err", err.Error())
		return prs.count
	}
	if open {
		return prs.count - 1
	}
	return prs.count
}

// startTicket moves a claimed run's ticket In Progress and records the state the
// ticket held before the claim, which a requeue or an abandon restores it to. A
// failed Linear write is logged here, once, with the reason, and never fails the
// poll or withholds the dispatch: the board's state is not worth a run's start.
func startTicket(ctx context.Context, d Deps, claim Claim) {
	prior, err := d.TicketStates.StartTicket(ctx, claim.RunID)
	if err != nil {
		d.Logger.Warn("ticketStateNotSet", "run", claim.RunID, "err", err.Error())
		return
	}
	if prior == "" {
		return
	}
	if err := d.Queue.RecordTicketState(ctx, claim.RunID, prior); err != nil {
		d.Logger.Warn("ticketStateNotRecorded", "run", claim.RunID, "err", err.Error())
	}
}

// restoreTicket puts a requeued or abandoned ticket back to the state it held
// before its claim. A Linear write that fails is logged here, once, with the
// reason, and never withholds the requeue or the abandon.
func restoreTicket(ctx context.Context, d Deps, ticketID, stateID string) {
	if stateID == "" {
		return
	}
	if err := d.TicketStates.RestoreTicket(ctx, ticketID, stateID); err != nil {
		d.Logger.Warn("ticketStateNotRestored", "ticket", ticketID, "err", err.Error())
	}
}

// dispatch starts the claimed run, returning it to the queue if GitHub refused
// it. A release that fails too is joined to the dispatch error rather than
// replacing it, so the run is not silently left claimed.
func dispatch(ctx context.Context, d Deps, claim Claim) error {
	recordVerdict(ctx, d, claim)
	err := d.Workflow.Dispatch(ctx, claim)
	if err == nil {
		d.Logger.Info("runDispatched", "run", claim.RunID, "repo", claim.Repo, "priority", claim.Priority, "verdict", string(claim.Verdict))
		return nil
	}
	d.Logger.Error("runDispatchFailed", "run", claim.RunID, "repo", claim.Repo, "err", err)
	if rerr := d.Queue.Release(ctx, claim.RunID, d.Now()); rerr != nil {
		return errors.Join(err, rerr)
	}
	return err
}
