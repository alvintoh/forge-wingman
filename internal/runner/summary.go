package runner

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/money"
)

const (
	// maxSummaryBytes keeps the summary under Linux's 128 KiB limit on one argument
	// or environment string, which is how the record job receives it.
	maxSummaryBytes  = 64 << 10
	maxEditedFiles   = 200
	maxPathBytes     = 512
	maxModelBytes    = 200
	maxPhaseDuration = 24 * time.Hour
	maxCount         = 1 << 40
	maxSummaryAge    = 7 * 24 * time.Hour
	maxClockSkew     = 5 * time.Minute
)

// MaxCostMicros is the ceiling on one settled record's cost, in micro-dollars,
// used as a corruption bound rather than a legitimate maximum: a record's
// settled cost sums its attempts (PriorSettledProviderCostMicros plus the
// current one), each bounded only by the $1,000,000 ValidCost accepts on a
// summary, so a retried run can legitimately total more than one attempt's
// ceiling. An estimate leaves a record outside the range out of its mean rather
// than clamping it — dropping is intended, since the estimator only needs a
// bound on how far one corrupt row can move it.
const MaxCostMicros money.Micros = 1_000_000 * money.Dollar

// maxCost is the per-summary cost ceiling in dollars, the same bound as
// MaxCostMicros.
const maxCost = float64(MaxCostMicros) / float64(money.Dollar)

// maxReviewFindings and maxFindingBytes bound the findings a run carries of the
// pre-open review — a review pass's findings plus a guard scan's, in a summary
// and in the fix-round state record a later job reads — and never let one long
// finding crowd out the rest.
const (
	maxReviewFindings = 24
	maxFindingBytes   = 512
)

// ErrSummaryMissing reports a record job that received no build summary.
var ErrSummaryMissing = errors.New("no build summary")

// ErrSummaryUnreported marks a build whose summary did not reach the record job.
var ErrSummaryUnreported = errors.New("summary not reported")

// Summary is what a build reports for the record job to write, since the build's
// own identity cannot write the run store.
type Summary struct {
	Outcome     Outcome    `json:"outcome"`
	StopReason  StopReason `json:"stop_reason,omitempty"`
	StopDetail  string     `json:"stop_detail,omitempty"`
	Phase       Phase      `json:"phase"`
	Steps       []Step     `json:"steps,omitempty"`
	EditedFiles []string   `json:"edited_files,omitempty"`
	// PlanFiles is the plan's repository-relative file list the build ran
	// against, which pr-meta reads when no plan record exists.
	PlanFiles    []string         `json:"plan_files,omitempty"`
	DiffLines    DiffLines        `json:"diff_lines"`
	DurationsMS  map[string]int64 `json:"durations_ms,omitempty"`
	RuleStackSHA string           `json:"rule_stack_sha,omitempty"`
	Branch       string           `json:"branch,omitempty"`
	UsageWarning string           `json:"usage_warning,omitempty"`
	// Cache is each phase's own prompt-cache figures, keyed by phase (AC1).
	Cache map[string]PhaseCache `json:"cache,omitempty"`
	// Ready is FR-5's draft-vs-ready decision, from the pre-PR loop (FR-28):
	// true only when the checks passed and the review found nothing open.
	Ready bool `json:"ready"`
	// FindingsOnly is set when a run that is not ready is held back by its open
	// findings alone: the review stage ended without an error, left at least one
	// finding open — a ticket finding with no reading stated included — or a
	// fix round's change never re-reviewed, with nothing that sets NeedsOwner
	// and no stop reason. The PR then opens ready
	// with those findings listed, so only a review that errored or a stop still
	// holds it a draft (FR-5).
	FindingsOnly bool `json:"findings_only,omitempty"`
	// NeedsOwner is set when a run that is not ready ended its pre-open review
	// red for the owner: a gate still failing once the fix rounds stopped, on
	// their limit, on the review stage's time or on the run's. The PR then opens ready and pr-meta marks it for the owner.
	// It never travels with Ready, FindingsOnly or a stop reason.
	NeedsOwner bool `json:"needs_owner,omitempty"`
	// ChecksFailed is set when a run that is not ready stopped with a gate still
	// failing before its review, so no review ran. The PR opens as a draft unless a
	// gate repair resolves it. It never travels with Ready, FindingsOnly,
	// NeedsOwner or a stop reason.
	ChecksFailed bool   `json:"checks_failed,omitempty"`
	LoopDetail   string `json:"loop_detail,omitempty"`
	// CommitSubject is the subject the build committed with, and the PR's title.
	CommitSubject string `json:"commit_subject,omitempty"`
	// CommitBody is the commit message after its subject.
	CommitBody string `json:"commit_body,omitempty"`
	// PRSummary is the PR's one-line summary.
	PRSummary string    `json:"pr_summary,omitempty"`
	StartedAt time.Time `json:"started_at"`
	// ReadFiles is every repository file the agent's read tool calls touched,
	// and PeakContextTokens the largest context a single request read.
	ReadFiles         []string `json:"read_files,omitempty"`
	PeakContextTokens int64    `json:"peak_context_tokens,omitempty"`
	// ReviewFindings is each finding the pre-open review made and how the run
	// left it, which the PR body publishes so a reader sees what the run fixed
	// before opening the pull request (AC5).
	ReviewFindings []ReviewFinding `json:"review_findings,omitempty"`
	// ReviewFindingsOmitted is how many more findings the review made than
	// ReviewFindings carries, which the PR notes count rather than drop.
	ReviewFindingsOmitted int `json:"review_findings_omitted,omitempty"`
	// ReviewSecondRound is what the pre-open review's one extra fix round cost,
	// nil for a run that never took one: the PR notes publish it so the owner
	// prices the round on the first run that spends it.
	ReviewSecondRound *FixRoundCost `json:"review_second_round,omitempty"`
	// GuardsUntested is how many guards the diff adds the guard scan reached no
	// verdict for, because its budget or its per-run cap ran out or a probe
	// could not run: the PR notes report the count, so the owner sees what the
	// run did not prove. Zero when every guard got one.
	GuardsUntested int `json:"guards_untested,omitempty"`
	// ReviewFindingsOpen is how many of the review's findings the run left
	// unfixed, counted before ReviewFindings is capped: the PR's Verification
	// row reports it, so a finding the cap left out is still counted.
	ReviewFindingsOpen int `json:"review_findings_open,omitempty"`
	// ReviewFindingsOpenByGrade splits ReviewFindingsOpen by grade, the findings
	// the cap left out included. A summary written before grades carries none,
	// and ParseSummary reads its open findings as all high.
	ReviewFindingsOpenByGrade GradeCounts `json:"review_findings_open_by_grade,omitzero"`
	// FixRounds is each fix round the runner made on the pull request after it
	// opened (AC2, AC3, AC5), whose steps are in Steps.
	FixRounds []ReviewFixRound `json:"fix_rounds,omitempty"`
	// WorkflowChanges are the paths under .github/workflows/ the run put back
	// to its base, where the PR body names them and their dropped lines.
	WorkflowChanges []WorkflowChange `json:"workflow_changes,omitempty"`
	// WorkflowFilesOmitted is how many more files the run put back than
	// WorkflowChanges names.
	WorkflowFilesOmitted int `json:"workflow_files_omitted,omitempty"`
	// SecondTry is what became of a stalled build's second try, nil for a build
	// that needed none.
	SecondTry *SecondTry `json:"second_try,omitempty"`
	// testsNest is set once the run's own tests left a nested repository in the
	// worktree, so the commit leaves it out rather than losing the build, and
	// leftOut is how many the commit left out.
	testsNest bool
	leftOut   int
}

// FixRoundCost is one fix round's own spend: the round its step ran as, its
// tokens and its wall time.
type FixRoundCost struct {
	Round      int   `json:"round"`
	Tokens     Usage `json:"tokens"`
	DurationMS int64 `json:"duration_ms"`
}

// Step is one agent invocation in a run's build, distinct from Usage.Steps,
// which counts that invocation's own internal step_finish events.
type Step struct {
	Phase Phase  `firestore:"phase" json:"phase"`
	Round int    `firestore:"round" json:"round"`
	Model string `firestore:"model" json:"model"`
	// Harness is the agent CLI this step ran through, from the plan its model
	// names; empty for a step no harness ran.
	Harness string `firestore:"harness" json:"harness,omitempty"`
	// Detail names what drove this round (FR-6): the failing gate for a
	// check-rebuild or repair round, or the review's findings for the fix round;
	// empty for the initial build round and for the review round itself.
	Detail            string `firestore:"detail" json:"detail,omitempty"`
	Tokens            Usage  `firestore:"tokens" json:"tokens"`
	DurationMS        int64  `firestore:"duration_ms" json:"duration_ms"`
	CompletionsObject string `firestore:"completions_object" json:"completions_object"`
	// PeakContextTokens is the largest context one of this step's requests read.
	PeakContextTokens int64 `firestore:"peak_context_tokens" json:"peak_context_tokens,omitempty"`
	// At is when the step started. The step is priced per event time by
	// Rates.At, but nothing of that time survives the events themselves, so
	// the record job reads this back to tag the run's own time of use.
	At time.Time `firestore:"at" json:"at"`
}

// ReviewFinding is one finding the pre-open review made and how the run left
// it: a guard the guard scan broke, or a review pass's own finding, and whether
// the fix round resolved it. The PR body lists them, so a reader sees what the
// run fixed before it opened the pull request.
type ReviewFinding struct {
	Finding    string `json:"finding"`
	Resolution string `json:"resolution"`
	// Source is the model that first reported the finding, empty for a guard.
	Source string `json:"source,omitempty"`
	// Grade is the newest grade the finding was given; a row written before
	// grades reads as high.
	Grade Grade `json:"grade"`
	// Reading is, for a finding that disputes the ticket, the reading of the
	// ticket closest to its text that a fix round built and stated, the newest
	// one when several rounds did; empty for any other finding.
	Reading string `json:"reading,omitempty"`
}

// GradeCounts is how many findings the run left open at each grade.
type GradeCounts struct {
	High int `json:"high"`
	Med  int `json:"med"`
	Low  int `json:"low"`
}

// add counts one more open finding at g.
func (c *GradeCounts) add(g Grade) {
	*c.at(g)++
}

// of is how many open findings c counts at g.
func (c GradeCounts) of(g Grade) int {
	return *c.at(g)
}

// at is c's count for g, the high count for a grade outside the three.
func (c *GradeCounts) at(g Grade) *int {
	switch g {
	case GradeMed:
		return &c.Med
	case GradeLow:
		return &c.Low
	case GradeHigh:
	}
	return &c.High
}

// total is every open finding c counts.
func (c GradeCounts) total() int {
	return c.High + c.Med + c.Low
}

// PhaseCache is one phase's prompt-cache figures: what its first request read
// fresh and from the provider's cache, and the cached share of every input token
// the phase read. Both harnesses report a request's input exclusive of what it
// read from cache, so a first request's fresh tokens are its own input and its
// cached tokens its cache read.
type PhaseCache struct {
	FirstFresh  int64 `firestore:"first_fresh" json:"first_fresh"`
	FirstCached int64 `firestore:"first_cached" json:"first_cached"`
	// CachedShare is the share of the phase's whole input — fresh and cached
	// together — that came from the provider's cache.
	CachedShare float64 `firestore:"cached_share" json:"cached_share"`
}

// CachedShare is the share of a fresh + cached input total that came from the
// provider's cache, zero when neither count is positive. A count below zero
// reads as zero, and the two are widened to float64 before summing so their
// int64 sum cannot overflow and the share stays between zero and one.
func CachedShare(fresh, cached int64) float64 {
	fresh, cached = max(fresh, 0), max(cached, 0)
	if total := float64(fresh) + float64(cached); total > 0 {
		return float64(cached) / total
	}
	return 0
}

// AddTokens adds one count n to a running total, reading a negative total or n
// as zero and stopping at the int64 maximum so a total of counts cannot wrap.
func AddTokens(total, n int64) int64 {
	total, n = max(total, 0), max(n, 0)
	if total > math.MaxInt64-n {
		return math.MaxInt64
	}
	return total + n
}

const (
	// PhaseCacheNone is what a view prints for a phase that made no model
	// request.
	PhaseCacheNone = "none"
	// PhaseCacheNotRecorded is what a view prints when there is no share to
	// print: "not recorded" means no cache map, "none" means no request in that
	// phase, and a phase whose first request read no tokens reads as not recorded.
	PhaseCacheNotRecorded = "not recorded"
)

// PhaseCacheCell renders phase's prompt-cache figures from cache — one run's own,
// or a plan's trailing runs' — as a view prints them: the share of the phase's
// first request and of its whole input that came from the provider's cache. A
// phase the map holds no figures for reads PhaseCacheNone, and a map holding no
// phase at all reads PhaseCacheNotRecorded, so a view never prints a share that
// was never read.
func PhaseCacheCell(cache map[string]PhaseCache, phase Phase) string {
	first, whole, word := phaseCacheFigures(cache, phase)
	if word != "" {
		return word
	}
	return fmt.Sprintf("%s first, %s phase", percentShare(first), percentShare(whole))
}

// PhaseCacheFirstShare returns the fraction behind PhaseCacheCell's first-request
// figure: the share of the phase's first request that came from the provider's
// cache, between 0 and 1. It is nil wherever the cell prints a word, so a share
// of zero is a cold phase and nil is no share to read.
func PhaseCacheFirstShare(cache map[string]PhaseCache, phase Phase) *float64 {
	first, _, word := phaseCacheFigures(cache, phase)
	if word != "" {
		return nil
	}
	return &first
}

// phaseCacheFigures reads phase's first-request and whole-phase shares from
// cache, or the word that stands in for them. Both renderers read it, so the
// cell only formats the shares and cannot disagree with them. A phase whose
// first request read no tokens has no first share to print, and the cell prints
// no whole-phase share beside a missing one, so it is a word too.
func phaseCacheFigures(cache map[string]PhaseCache, phase Phase) (first, whole float64, word string) {
	c, ok := cache[string(phase)]
	if !ok {
		if len(cache) == 0 {
			return 0, 0, PhaseCacheNotRecorded
		}
		return 0, 0, PhaseCacheNone
	}
	if c.FirstFresh+c.FirstCached == 0 {
		return 0, 0, PhaseCacheNotRecorded
	}
	return CachedShare(c.FirstFresh, c.FirstCached), c.CachedShare, ""
}

// percentShare renders a 0-1 share as a whole percentage.
func percentShare(share float64) string {
	return fmt.Sprintf("%.0f%%", share*100)
}

type ending struct {
	outcome Outcome
	reason  StopReason
	phase   Phase
}

// buildEndings are the outcome, stop reason and phase combinations a build reports.
var buildEndings = func() map[ending]bool {
	m := map[ending]bool{
		{OutcomeInfraFailure, StopSetup, ""}:                       true,
		{OutcomeStopped, StopIdentityMismatch, ""}:                 true,
		{OutcomeStopped, StopTicketMissing, ""}:                    true,
		{OutcomeStopped, StopTicketNotDelivered, ""}:               true,
		{OutcomeStopped, StopModelInvalid, PhaseProjection}:        true,
		{OutcomeStopped, StopCredentialAbsent, PhaseProjection}:    true,
		{OutcomeStopped, StopProjectionMissing, PhaseProjection}:   true,
		{OutcomeStopped, StopProjectionInvalid, PhaseProjection}:   true,
		{OutcomeInfraFailure, StopProjectionRead, PhaseProjection}: true,
		{OutcomeInfraFailure, StopWorktree, PhaseWorktree}:         true,
		{OutcomeInfraFailure, StopAgentContainer, PhaseAgentStart}: true,
		{OutcomeStopped, StopProjectionMissing, PhasePlan}:         true,
		{OutcomeStopped, StopProjectionInvalid, PhasePlan}:         true,
		{OutcomeStopped, StopChecksConfigInvalid, PhaseProjection}: true,
		{OutcomeInfraFailure, StopWorktree, PhaseProjection}:       true,
		{OutcomeInfraFailure, StopChecksRun, PhaseProjection}:      true,
		{OutcomeInfraFailure, StopProjectionRead, PhasePlan}:       true,
		{OutcomeInfraFailure, StopCompletions, PhasePlan}:          true,
		{OutcomeInfraFailure, StopAgentContainer, PhasePlan}:       true,
		{OutcomeAgentFailed, StopAgentTimeout, PhasePlan}:          true,
		{OutcomeAgentFailed, StopAgentExit, PhasePlan}:             true,
		{OutcomeStopped, StopPlanInvalid, PhasePlan}:               true,
		{OutcomeStopped, StopWorkflowChange, PhasePlan}:            true,
		{OutcomeStopped, StopRunBudget, PhasePlan}:                 true,
		{OutcomeBudgetStop, StopAllowanceExhausted, PhasePlan}:     true,
		{OutcomeInfraFailure, StopModelUnavailable, PhasePlan}:     true,
		{OutcomeStopped, StopProviderSetting, PhasePlan}:           true,
		{OutcomeInfraFailure, StopCompletions, PhaseBuild}:         true,
		{OutcomeInfraFailure, StopAgentContainer, PhaseBuild}:      true,
		{OutcomeAgentFailed, StopAgentTimeout, PhaseBuild}:         true,
		{OutcomeAgentFailed, StopAgentExit, PhaseBuild}:            true,
		{OutcomeAgentFailed, StopAgentNoProgress, PhaseBuild}:      true,
		{OutcomeBudgetStop, StopAllowanceExhausted, PhaseBuild}:    true,
		{OutcomeInfraFailure, StopModelUnavailable, PhaseBuild}:    true,
		{OutcomeStopped, StopProviderSetting, PhaseBuild}:          true,
		{OutcomeInfraFailure, StopChecksRun, PhaseBuild}:           true,
		{OutcomeStopped, StopFormatterOutsideDiff, PhaseBuild}:     true,
		{OutcomeStopped, StopRunBudget, PhaseBuild}:                true,
		// A review-phase failure ends a build at PhaseReview only for a formatter
		// that left the run's diff or could not be stopped, a provider-setting refusal, which still
		// bundles its draft, and a panic below: any other forces a draft and the
		// build proceeds to PhaseCommit instead (FR-5).
		{OutcomeStopped, StopFormatterOutsideDiff, PhaseReview}: true,
		{OutcomeInfraFailure, StopChecksRun, PhaseReview}:       true,
		// Opening a first try's saved edits again.
		{OutcomeInfraFailure, StopWorktree, PhaseBuild}:    true,
		{OutcomeStopped, StopGitTampered, PhaseBuild}:      true,
		{OutcomeStopped, StopProviderSetting, PhaseReview}: true,

		{OutcomeStopped, StopGitTampered, PhaseCommit}:    true,
		{OutcomeStopped, StopHeadMoved, PhaseCommit}:      true,
		{OutcomeInfraFailure, StopCommit, PhaseCommit}:    true,
		{OutcomeStopped, StopSecretInBranch, PhaseCommit}: true,
		{OutcomeStopped, StopWorkflowChange, PhaseCommit}: true,
		{OutcomeNoChanges, "", PhaseCommit}:               true,
		{OutcomeBuilt, "", PhaseCommit}:                   true,
	}
	for _, p := range []Phase{PhaseProjection, PhaseWorktree, PhaseAgentStart, PhasePlan, PhaseBuild, PhaseReview, PhaseCommit} {
		m[ending{OutcomeInfraFailure, StopPanic, p}] = true
	}
	return m
}()

// checksDuration is the DurationsMS key for the run's total check time. That
// time is already inside the build and review phases' own durations, so
// BillableMinutes leaves it out.
const checksDuration = "checks"

var buildPhases = map[Phase]bool{
	PhaseProjection: true, PhaseWorktree: true, PhaseAgentStart: true, PhasePlan: true, PhaseBuild: true, PhaseReview: true,
	PhaseFixReview: true, PhaseRebase: true, PhaseGateRepair: true, PhaseCommit: true,
}

// SetupSummary is the summary of a build that failed before it could start.
func SetupSummary(err error, now time.Time) Summary {
	return Summary{
		Outcome:    OutcomeInfraFailure,
		StopReason: StopSetup,
		StopDetail: truncate(err.Error(), stopDetailLimit),
		StartedAt:  now,
	}
}

// StoppedSummary is the summary of a build that stopped before it could start
// for reason.
func StoppedSummary(reason StopReason, err error, now time.Time) Summary {
	return Summary{
		Outcome:    OutcomeStopped,
		StopReason: reason,
		StopDetail: truncate(err.Error(), stopDetailLimit),
		StartedAt:  now,
	}
}

// Encode renders the summary as one line of JSON within maxSummaryBytes,
// giving up read and plan files first, then dropped workflow changes, fix
// rounds, oldest steps, review findings, and edited files last, until it fits.
// A step the summary's ending requires is kept.
func (s Summary) Encode() (string, error) {
	s.EditedFiles = capFiles(s.EditedFiles)
	s.PlanFiles = capFiles(s.PlanFiles)
	s.ReadFiles = capFiles(s.ReadFiles)
	s.capWorkflowFiles()
	s.WorkflowChanges = capWorkflowLines(s.WorkflowChanges)
	for {
		b, err := json.Marshal(s)
		if err != nil {
			return "", err
		}
		if len(b) <= maxSummaryBytes {
			return string(b), nil
		}
		switch {
		case len(s.ReadFiles) > 0:
			s.ReadFiles = s.ReadFiles[:len(s.ReadFiles)/2]
		case len(s.PlanFiles) > 0:
			s.PlanFiles = s.PlanFiles[:len(s.PlanFiles)/2]
		case omitLastWorkflowLines(s.WorkflowChanges):
		case len(s.FixRounds) > 0:
			s.FixRounds = s.FixRounds[1:]
		case s.canDropStep():
			s.Steps = s.Steps[1:]
		case len(s.ReviewFindings) > 0:
			s.ReviewFindingsOmitted += len(s.ReviewFindings) - len(s.ReviewFindings)/2
			s.ReviewFindings = s.ReviewFindings[:len(s.ReviewFindings)/2]
		case len(s.EditedFiles) > 0:
			s.EditedFiles = s.EditedFiles[:len(s.EditedFiles)/2]
		default:
			return "", fmt.Errorf("summary is %d bytes, over %d", len(b), maxSummaryBytes)
		}
	}
}

// canDropStep reports whether the oldest step can be dropped without leaving
// the summary without the agent step its ending requires.
func (s Summary) canDropStep() bool {
	if len(s.Steps) == 0 {
		return false
	}
	if s.Phase != PhaseCommit && s.Outcome != OutcomeAgentFailed && s.Outcome != OutcomeBudgetStop {
		return true
	}
	agentStep := s.Phase
	if s.Phase == PhaseCommit {
		agentStep = PhaseBuild
	}
	return len(s.Steps) > 1 && slices.ContainsFunc(s.Steps[1:], func(st Step) bool { return st.Phase == agentStep })
}

func capFiles(files []string) []string {
	if len(files) > maxEditedFiles {
		files = files[:maxEditedFiles]
	}
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = truncate(f, maxPathBytes)
	}
	return out
}

// capFindings bounds how many findings a summary carries and how long each is.
// The run that reports them and the job that reads them both apply it, so what
// one writes is what the other accepts.
func capFindings(findings []ReviewFinding) []ReviewFinding {
	if len(findings) > maxReviewFindings {
		findings = findings[:maxReviewFindings]
	}
	out := make([]ReviewFinding, len(findings))
	for i, f := range findings {
		out[i] = ReviewFinding{Finding: truncate(f.Finding, maxFindingBytes), Resolution: truncate(f.Resolution, maxFindingBytes),
			Source: f.Source, Grade: f.Grade, Reading: truncate(f.Reading, maxFindingBytes)}
	}
	return out
}

// setReviewFindings records rows, capped, how many the cap left out and how many
// of them all the run left open, in all and by grade.
func (s *Summary) setReviewFindings(rows []ReviewFinding) {
	s.ReviewFindingsOpenByGrade = openByGrade(rows)
	s.ReviewFindingsOpen = s.ReviewFindingsOpenByGrade.total()
	s.ReviewFindings = capFindings(rows)
	s.ReviewFindingsOmitted = len(rows) - len(s.ReviewFindings)
}

// mergePaths appends add's repository paths to paths in first-seen order and
// without repeats, so two phases or rounds touching one file name it once. A
// path that stays outside the repository is left out: the summary carries only
// what the run could have touched inside it.
func mergePaths(paths, add []string) []string {
	seen := make(map[string]bool, len(paths))
	for _, p := range paths {
		seen[p] = true
	}
	for _, p := range add {
		p = truncate(p, maxPathBytes)
		if !repoRelative(p) || seen[p] {
			continue
		}
		seen[p] = true
		paths = append(paths, p)
	}
	return paths
}

// decodeSummary decodes raw without checking it against the run it came from.
// Open findings it does not grade count as high.
func decodeSummary(raw string) (Summary, error) {
	if raw == "" {
		return Summary{}, ErrSummaryMissing
	}
	if len(raw) > maxSummaryBytes {
		return Summary{}, fmt.Errorf("summary is %d bytes, over %d", len(raw), maxSummaryBytes)
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	var s Summary
	if err := dec.Decode(&s); err != nil {
		return Summary{}, fmt.Errorf("decoding summary: %w", err)
	}
	if dec.More() {
		return Summary{}, errors.New("trailing data after summary")
	}
	if s.ReviewFindingsOpenByGrade == (GradeCounts{}) {
		s.ReviewFindingsOpenByGrade.High = s.ReviewFindingsOpen
	}
	return s, nil
}

// ParseSummary decodes and validates a summary written by attempt attemptID's build
// of ticket t. The build shares a machine with the model, so every field is checked
// against what this run could have produced.
func ParseSummary(raw, attemptID string, t Ticket, now time.Time) (Summary, error) {
	s, err := decodeSummary(raw)
	if err != nil {
		return Summary{}, err
	}
	if err := s.validate(attemptID, t, now); err != nil {
		return Summary{}, err
	}
	s.StopDetail = truncate(s.StopDetail, stopDetailLimit)
	s.UsageWarning = truncate(s.UsageWarning, stopDetailLimit)
	s.LoopDetail = startAndEnd(s.LoopDetail, stopDetailLimit)
	if s.SecondTry != nil {
		s.SecondTry.Detail = truncate(s.SecondTry.Detail, secondTryDetailLimit)
	}
	s.CommitSubject = truncate(s.CommitSubject, stopDetailLimit)
	s.CommitBody = truncate(s.CommitBody, maxTicketBodyBytes)
	s.PRSummary = truncate(s.PRSummary, stopDetailLimit)
	s.EditedFiles = capFiles(s.EditedFiles)
	s.PlanFiles = capFiles(s.PlanFiles)
	s.ReadFiles = capFiles(s.ReadFiles)
	s.ReviewFindings = capFindings(s.ReviewFindings)
	s.WorkflowChanges = capWorkflowLines(s.WorkflowChanges)
	return s, nil
}

func (s Summary) validate(attemptID string, t Ticket, now time.Time) error {
	if !buildEndings[ending{s.Outcome, s.StopReason, s.Phase}] {
		return fmt.Errorf("outcome %q, stop reason %q at phase %q is not a build ending",
			truncate(string(s.Outcome), logErrorLimit), truncate(string(s.StopReason), logErrorLimit),
			truncate(string(s.Phase), logErrorLimit))
	}
	// A build names its branch once the worktree exists and gains a step for
	// whichever phase's agent ran once that agent's events are uploaded, so an
	// ending past each point that lacks the field did not come from a build.
	if (s.Phase == PhasePlan || s.Phase == PhaseBuild || s.Phase == PhaseReview || s.Phase == PhaseCommit) && s.Branch == "" {
		return errors.New("an ending past the worktree names no branch")
	}
	agentStep := s.Phase
	if s.Phase == PhaseCommit {
		agentStep = PhaseBuild
	}
	if s.Phase == PhaseCommit || s.Outcome == OutcomeAgentFailed || s.Outcome == OutcomeBudgetStop {
		if !hasStep(s.Steps, agentStep) {
			return errors.New("an ending past the worktree names no build step")
		}
	}
	// The run's own window is checked first, so a step's time below is only
	// ever measured against one that this build could have reported.
	if s.StartedAt.IsZero() || s.StartedAt.After(now.Add(maxClockSkew)) || s.StartedAt.Before(now.Add(-maxSummaryAge)) {
		return errors.New("start time is out of range")
	}
	for _, step := range s.Steps {
		if err := step.validate(attemptID); err != nil {
			return err
		}
		// A step starts inside the run that reported it, so its own time
		// sits between the run's start and now; the clock skew covers the
		// build's and the record job's own clocks.
		if step.At.IsZero() || step.At.After(now.Add(maxClockSkew)) || step.At.Before(s.StartedAt.Add(-maxClockSkew)) {
			return errors.New("a step's start time is outside the run")
		}
	}
	if len(s.EditedFiles) > maxEditedFiles {
		return fmt.Errorf("%d edited files, over %d", len(s.EditedFiles), maxEditedFiles)
	}
	for _, f := range s.EditedFiles {
		if !repoRelative(f) {
			return fmt.Errorf("edited file %q is not a path inside the repository", truncate(f, logErrorLimit))
		}
	}
	if len(s.PlanFiles) > maxEditedFiles {
		return fmt.Errorf("%d plan files, over %d", len(s.PlanFiles), maxEditedFiles)
	}
	for _, f := range s.PlanFiles {
		if !repoRelative(f) {
			return fmt.Errorf("plan file %q is not a path inside the repository", truncate(f, logErrorLimit))
		}
	}
	if len(s.ReadFiles) > maxEditedFiles {
		return fmt.Errorf("%d read files, over %d", len(s.ReadFiles), maxEditedFiles)
	}
	for _, f := range s.ReadFiles {
		if !repoRelative(f) {
			return fmt.Errorf("read file %q is not a path inside the repository", truncate(f, logErrorLimit))
		}
	}
	if len(s.ReviewFindings) > maxReviewFindings {
		return fmt.Errorf("%d review findings, over %d", len(s.ReviewFindings), maxReviewFindings)
	}
	for _, f := range s.ReviewFindings {
		if !printable(f.Finding) || !printable(f.Resolution) || !printable(f.Reading) {
			return errors.New("a review finding, its resolution or its reading is not one printable line")
		}
		if f.Source != "" && !ValidModel(f.Source) {
			return errors.New("a review finding's source is not provider/model")
		}
	}
	if r := s.ReviewSecondRound; r != nil {
		if r.Round <= 0 || int64(r.Round) > maxCount {
			return fmt.Errorf("second fix round %d is out of range", r.Round)
		}
		if err := r.Tokens.validate(); err != nil {
			return err
		}
		if r.DurationMS < 0 || r.DurationMS > maxPhaseDuration.Milliseconds() {
			return fmt.Errorf("second fix round duration %d ms is out of range", r.DurationMS)
		}
	}
	if err := s.validateSecondTry(); err != nil {
		return err
	}
	for _, r := range s.FixRounds {
		if err := ValidateFixRound(attemptID, r); err != nil {
			return err
		}
	}
	if err := validateWorkflowChanges(s.WorkflowChanges, s.WorkflowFilesOmitted); err != nil {
		return err
	}
	if s.PeakContextTokens < 0 || s.PeakContextTokens > maxCount {
		return fmt.Errorf("peak context tokens %d is out of range", s.PeakContextTokens)
	}
	if s.ReviewFindingsOmitted < 0 || int64(s.ReviewFindingsOmitted) > maxCount {
		return fmt.Errorf("omitted review finding count %d is out of range", s.ReviewFindingsOmitted)
	}
	if s.GuardsUntested < 0 || int64(s.GuardsUntested) > maxCount {
		return fmt.Errorf("untested guard count %d is out of range", s.GuardsUntested)
	}
	if s.ReviewFindingsOpen < 0 || s.ReviewFindingsOpen > len(s.ReviewFindings)+s.ReviewFindingsOmitted {
		return fmt.Errorf("open review finding count %d is out of range", s.ReviewFindingsOpen)
	}
	if err := s.validateOpenByGrade(); err != nil {
		return err
	}
	if s.FindingsOnly {
		switch {
		case s.Ready:
			return errors.New("a findings-only summary is also ready")
		case s.ReviewFindingsOpen == 0:
			return errors.New("a findings-only summary left no finding open")
		case s.StopReason != "":
			return errors.New("a findings-only summary also carries a stop reason")
		}
	}
	if s.NeedsOwner {
		switch {
		case s.Ready:
			return errors.New("a needs-owner summary is also ready")
		case s.FindingsOnly:
			return errors.New("a needs-owner summary is also findings-only")
		case s.StopReason != "":
			return errors.New("a needs-owner summary also carries a stop reason")
		}
	}
	if s.ChecksFailed && (s.Ready || s.FindingsOnly || s.NeedsOwner || s.StopReason != "") {
		return errors.New("a checks-failed summary also carries a verdict or a stop reason")
	}
	for _, n := range []int64{s.DiffLines.Added, s.DiffLines.Removed} {
		if n < 0 || n > maxCount {
			return fmt.Errorf("diff line count %d is out of range", n)
		}
	}
	for p, ms := range s.DurationsMS {
		if !buildPhases[Phase(p)] && p != checksDuration {
			return fmt.Errorf("duration for %q, which is not a build phase or the checks", truncate(p, logErrorLimit))
		}
		if ms < 0 || ms > maxPhaseDuration.Milliseconds() {
			return fmt.Errorf("duration %d ms for %s is out of range", ms, p)
		}
	}
	for p, c := range s.Cache {
		if !buildPhases[Phase(p)] {
			return fmt.Errorf("cache figures for %q, which is not a build phase", truncate(p, logErrorLimit))
		}
		if c.FirstFresh < 0 || c.FirstFresh > maxCount || c.FirstCached < 0 || c.FirstCached > maxCount {
			return errors.New("a phase's first-request token count is out of range")
		}
		if !(c.CachedShare >= 0 && c.CachedShare <= 1) {
			return errors.New("a phase's cached share is outside 0-1")
		}
	}
	if !printable(s.CommitSubject) || !printable(s.PRSummary) {
		return errors.New("commit subject or PR summary is not one printable line")
	}
	if s.RuleStackSHA != "" && !shaPattern.MatchString(s.RuleStackSHA) {
		return errors.New("rule-stack sha is not a commit sha")
	}
	if s.Branch != "" && s.Branch != BranchName(t.BranchSegment(), attemptID) {
		return errors.New("branch is not this run's")
	}
	return nil
}

// validateOpenByGrade holds the open counts by grade to the rows they count:
// they sum to ReviewFindingsOpen, and no grade counts fewer than the open rows
// the summary lists at it.
func (s Summary) validateOpenByGrade() error {
	c := s.ReviewFindingsOpenByGrade
	for _, n := range []int{c.High, c.Med, c.Low} {
		if int64(n) > maxCount {
			return fmt.Errorf("open review finding count by grade %d is out of range", n)
		}
	}
	if c.total() != s.ReviewFindingsOpen {
		return fmt.Errorf("open review findings by grade sum to %d, not %d", c.total(), s.ReviewFindingsOpen)
	}
	listed := openByGrade(s.ReviewFindings)
	for _, g := range grades {
		if c.of(g) < listed.of(g) {
			return fmt.Errorf("%d open %s review findings counted, %d listed", c.of(g), g, listed.of(g))
		}
	}
	return nil
}

func (u Usage) validate() error {
	for _, n := range []int64{u.Input, u.Output, u.Reasoning, u.CacheRead, u.CacheWrite, int64(u.Steps)} {
		if n < 0 || n > maxCount {
			return fmt.Errorf("token count %d is out of range", n)
		}
	}
	if !ValidCost(u.Cost) {
		return errors.New("cost is out of range")
	}
	return nil
}

func hasStep(steps []Step, phase Phase) bool {
	for _, st := range steps {
		if st.Phase == phase {
			return true
		}
	}
	return false
}

// validate checks a step's model, harness, tokens, duration and completions
// object against attemptID's run.
func (st Step) validate(attemptID string) error {
	if !ValidModel(st.Model) {
		return errors.New("model is not provider/model")
	}
	if st.Harness != "" && !knownHarness(st.Harness) {
		return fmt.Errorf("harness %q is not one this run can route to", truncate(st.Harness, logErrorLimit))
	}
	if err := st.Tokens.validate(); err != nil {
		return err
	}
	if !DurationInRange(st.DurationMS) {
		return fmt.Errorf("step duration %d ms is out of range", st.DurationMS)
	}
	if st.PeakContextTokens < 0 || st.PeakContextTokens > maxCount {
		return fmt.Errorf("step peak context tokens %d is out of range", st.PeakContextTokens)
	}
	if st.CompletionsObject != completionsObject(attemptID, st.Phase, st.Round) {
		return errors.New("completions object is not this run's")
	}
	return nil
}

// repoRelative reports whether f is a non-empty path that stays inside the repository.
func repoRelative(f string) bool {
	if f == "" || strings.ContainsRune(f, 0) || strings.HasPrefix(f, "/") {
		return false
	}
	return !slices.Contains(strings.Split(f, "/"), "..")
}

func completionsObject(attemptID string, phase Phase, round int) string {
	return "completions/" + attemptID + "-" + string(phase) + "-" + strconv.Itoa(round) + ".jsonl"
}
