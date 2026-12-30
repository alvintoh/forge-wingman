package dispatcher

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/alvintoh/forge-wingman/internal/providers"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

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
	// GoUsage is optional: left unset, admission judges the OpenCode Go plan by
	// its fixed limits and logs goUsageNotRead.
	GoUsage   GoUsageReader
	Breaker   Breaker
	Phases    Phases
	PeakModes PeakModes
	OpenPRs   OpenPRs
	// Branches reads the merge state of an auto-merge pull request and asks
	// GitHub to bring it up to date.
	Branches BranchUpdater
	// PullRequests reads the merged run PRs the rewrite rate is measured from,
	// and Rewrites records each measurement on its run row and reads the samples
	// the rate is read over.
	PullRequests PullRequests
	Rewrites     Rewrites
	// OpenRewrites records each open runner PR's lines so far, which the
	// Autonomy trend draws it at while it is still open.
	OpenRewrites OpenRewriteStore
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
	// Teller tells a run's Linear agent session why its build waits.
	Teller Teller
	// Checks records, on each run's row, the agent's head commit and the result
	// of its required checks.
	Checks ChecksDeps
	// RulesetMarks remembers the repositories whose rules were seen to require
	// the merge checks; it is required, as without it no drift is noticed.
	RulesetMarks RulesetMarks
	// Runs reads workflow runs and their artifacts from GitHub, for settling a
	// claimed run whose run ended and for resuming one whose model result stands.
	Runs RunReader
	// Minutes keeps the per-account GitHub Actions minutes pauses.
	Minutes GitHubMinutesStore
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
		{"Branches", d.Branches != nil},
		{"PullRequests", d.PullRequests != nil},
		{"Rewrites", d.Rewrites != nil},
		{"OpenRewrites", d.OpenRewrites != nil},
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
		{"Teller", d.Teller != nil},
		{"Runs", d.Runs != nil},
		{"Minutes", d.Minutes != nil},
	} {
		if !dep.set {
			return dep.name
		}
	}
	return ""
}

// OpenPRs lists a repository's open pull requests: the ones review WIP
// admission counts, and the ones a branch update considers.
type OpenPRs interface {
	// OpenPulls returns repo's open pull requests.
	OpenPulls(ctx context.Context, repo string) ([]ClosedPR, error)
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
// record would only need once, at creation, and whether that run was withdrawn.
type Enqueuer interface {
	Enqueue(ctx context.Context, q Queued) error
	Exists(ctx context.Context, runID string) (exists, withdrawn bool, err error)
}

// TicketState is one ticket as the state read carries it: its Linear state
// type, and whether it is delegated to the configured agent.
type TicketState struct {
	StateType string
	Delegated bool
}

// TicketStates is Linear as a poll uses it: the state and delegate of the
// tickets runs wait on, which a ticket closed or no longer delegated to the
// runner is withdrawn by, and the moves a claim makes — the ticket a claimed
// run builds shows In Progress while the run holds it, and shows what it
// showed before the claim once that claim is undone.
type TicketStates interface {
	// TicketStateTypes returns the Linear state type and delegate of each named
	// ticket, keyed by identifier. A ticket Linear does not return is absent.
	TicketStateTypes(ctx context.Context, tickets []string) (map[string]TicketState, error)
	// StartTicket sets the ticket In Progress and reports the state it held
	// before, empty when the claim moved none.
	StartTicket(ctx context.Context, ticketID string) (string, error)
	// RestoreTicket returns the ticket to the state it held before its claim.
	RestoreTicket(ctx context.Context, ticketID, stateID string) error
	// HoldTicket adds the owner's hold label to the ticket, so it does not
	// start again by itself.
	HoldTicket(ctx context.Context, ticketID string) error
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

// TicketRefresher sets a queued run's ticket text, size, front-end flag, Linear
// address and blockers to the issue's, returning the names of the fields it
// changed. A run that is not queued, or already holds a plan, keeps its ticket.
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
// or is no longer delegated to the runner before a poll could claim them.
type Withdrawer interface {
	// UnclaimedTickets returns the ticket of every run waiting for a claim: the
	// queued and the planned.
	UnclaimedTickets(ctx context.Context) ([]string, error)
	// WithdrawRuns withdraws the named tickets' runs while they still wait for a
	// claim, recording each reason and at on its row, and returns how many it
	// withdrew. A run claimed, waiting, ended or settled since the poll read it
	// is left as it is.
	WithdrawRuns(ctx context.Context, reasons map[string]string, at time.Time) (int, error)
	// RequeueReopened returns a withdrawn run to the state it was withdrawn
	// from, queued or planned, for a ticket delegated and open again, keeping
	// an owner's retry note, and reports whether it did; a run no longer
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
	StageRunURLRecorder
	MinuteRunStore
	// RecordDeferralTold records, on a run row, the deferral condition its
	// ticket's agent session was last told, so a later poll tells it no more.
	RecordDeferralTold(ctx context.Context, runID, condition string) error
	// RecordWaitingOn records, on a run row, the condition that held it ahead of
	// TryClaim, so its stuck notice names that condition.
	RecordWaitingOn(ctx context.Context, runID, condition string) error
	// SettledHistory reads the settled run history at or after since: the one
	// read a poll's budget ceilings are summed from, whatever it walks (AC1).
	SettledHistory(ctx context.Context, since time.Time) (SettledHistory, error)
	RemovalStore
}

// RemovalStore is the queue's part in acting on the owner's requests to remove
// a running build: the requests still to act on, the steps that record the hold
// and the cancellation, failure without freeing the slot, and completion that
// frees it only after the hold is recorded.
type RemovalStore interface {
	Removals(ctx context.Context) ([]Removal, error)
	RecordRemovalHeld(ctx context.Context, runID string, at time.Time) error
	RecordRemovalCancelled(ctx context.Context, runID string, at time.Time) error
	FailRemoval(ctx context.Context, runID, reason string, at time.Time) error
	CompleteRemoval(ctx context.Context, runID string, at time.Time) (bool, error)
	RecordStageRunState(ctx context.Context, runID string, attempt int, stage, state string) error
}

// MinuteRunStore is the queue's part in settling workflow runs that ended and
// resuming the runs a minutes pause stopped.
type MinuteRunStore interface {
	// ClaimedRuns lists the claimed runs with no outcome whose Actions run is
	// known.
	ClaimedRuns(ctx context.Context) ([]StageRun, error)
	// SettleWorkflowEnded ends run's claim with reason and detail, keeping its
	// Actions run and stage, dropping its reservations, and returning the Linear
	// state its ticket held before the claim and whether it settled. A row that
	// changed since the read, or already recorded an outcome, is left alone.
	SettleWorkflowEnded(ctx context.Context, run StageRun, reason runner.StopReason, detail string, at time.Time) (ticketState string, settled bool, err error)
	// MinutesStoppedRuns lists every run stopped with the GitHub minutes reason
	// and not yet resumed.
	MinutesStoppedRuns(ctx context.Context) ([]StageRun, error)
	// ResumeMinutesStopped returns runID to the queue and returns its attempt:
	// the same one, to continue rerunURL, when that is non-empty, else the next
	// one, recording note.
	ResumeMinutesStopped(ctx context.Context, runID string, at time.Time, rerunURL, note string) (attempt int, err error)
	// RebuildClaim moves a claimed run whose rerun was refused to its next
	// attempt, rebooking its reservation there and recording note.
	RebuildClaim(ctx context.Context, runID string, attempt int, note string, at time.Time) (int, error)
}

// StageRunURLRecorder records the Actions run a claim's dispatch started on that
// claim's own reservation entry, which the running view links the stage by.
type StageRunURLRecorder interface {
	RecordStageRunURL(ctx context.Context, c Claim, url string) error
}

// Workflow starts one run in its target repository.
type Workflow interface {
	// Dispatch starts the run and returns the address of the Actions run the
	// reply names, empty when it names none.
	Dispatch(ctx context.Context, c Claim) (string, error)
	// SavedChoice is the owner's saved models every Dispatch sends, so a claim is
	// charged for the models it will run.
	SavedChoice(ctx context.Context) runner.ModelChoice
}

// ErrAlreadyQueued reports a ticket the queue already holds, which every poll
// after the first that enqueued it is expected to hit.
var ErrAlreadyQueued = errors.New("run is already queued")

// ErrDelegateMismatch reports a poll whose token reads as a Linear agent other
// than the configured delegate, so nothing it read may be acted on.
var ErrDelegateMismatch = errors.New("Linear delegate mismatch")
