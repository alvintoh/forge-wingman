package dispatcher

import (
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
	// StateType, DelegatedTo, Project, Milestone and the two times are read only
	// by the project query: the Linear state type, the delegate's id, the project's
	// name, the phase the issue belongs to, and when it was created and last changed.
	StateType   string
	DelegatedTo string
	Project     string
	Milestone   Milestone
	CreatedAt   time.Time
	UpdatedAt   time.Time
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
	// BlockerTitles maps each BlockedByOpen id to its title, read only by the
	// project query and empty when the reply did not carry one.
	BlockerTitles map[string]string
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
	// TicketURL is the ticket's Linear address, carried onto the run row so the
	// running view has the issue to link.
	TicketURL string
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
	// claim, which plans inside its own job — or repair, for an open pull
	// request's conflict. Dispatch sends it as the workflow's stage input only
	// for the plan and repair stages.
	Stage string
	// Attempt is the run's attempt the claim booked its reservation under, which the run settles it by.
	Attempt int
	// ClaimedAt is the moment the claim booked its reservation: the identity a
	// later write to that reservation matches on, so an address or a settle is
	// never applied to a claim booked since.
	ClaimedAt time.Time
	// ResumeURL is the Actions run whose failed jobs continue instead of a fresh
	// workflow dispatch, empty for a normal claim.
	ResumeURL string
	// ProbeAccount is the GitHub account this claim tries the day's one
	// build for during its minutes pause, empty for any other claim.
	ProbeAccount string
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
