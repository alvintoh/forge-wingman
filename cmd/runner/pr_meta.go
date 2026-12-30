package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

func init() {
	registerCommand("pr-meta",
		"-run-id <id> ...  render the PR's title and body from the run record",
		envProject, runWithEnv(prMeta))
}

// workRepo is where the workflow's own steps run, and the repository the pr-meta
// job checked out: the bundle is fetched into it.
const workRepo = "."

// mainRef is the ref the branch's changed files are measured against. It is the
// main the job checked out, whose history holds every commit a run is based on —
// which is why the checkout fetches it whole rather than its tip alone.
const mainRef = "origin/main"

// prMeta writes the PR's title, body, the branch segment the pushed branch must
// carry, whether it opens as a draft and whether to mark it eligible for
// auto-merge as outputs, from the run record's ticket, the build's summary and
// the branch's bundle.
//
// The write set is this job's own: the files the branch changes, read out of the
// bundle the model job uploaded, measured against the plan the run record
// carries, or the plan the build's summary carries when the record has none. An
// M or L run whose record carries no plan holds auto-merge and is named in the
// PR body.
func prMeta(ctx context.Context, logger *slog.Logger, e env, args []string) error {
	fs := flag.NewFlagSet("pr-meta", flag.ContinueOnError)
	runID := fs.String("run-id", "", "run record to read the ticket from")
	attemptID := fs.String("attempt-id", e.attemptID, "workflow attempt the build ran in")
	summary := fs.String("summary", "", "the build's summary, as JSON")
	checkReport := fs.String("failed-gate", "", "the check job's failed_gate output")
	gateRepair := fs.String("gate-repair", "", "how the repair of that gate ended, resolved, rejected or failed; empty when none ran")
	runURL := fs.String("run-url", "", "URL of the workflow run")
	loopDetail := fs.String("loop-detail", "", "the pre-PR loop's report of what it left open (FR-5)")
	template := fs.String("template", runner.DefaultPRTemplate, "pull request template to render")
	frontEndPaths := fs.String("front-end-paths", "", "the WINGMAN_FRONT_END_PATHS variable: a JSON object of repository to the path prefixes its front-end code lives under")
	bundle := fs.String("bundle", "", "path to the bundle the model job uploaded")
	branch := fs.String("branch", "", "the branch the model job bundled")
	repository := fs.String("repository", "", "the repository the run builds in, as owner/name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := e.identity.CheckAccount(); err != nil {
		return err
	}
	tmpl, err := os.ReadFile(*template)
	if err != nil {
		return fmt.Errorf("reading the PR template: %w", err)
	}
	fsc, err := ownRunClient(ctx, logger, e, *runID)
	if err != nil {
		return err
	}
	defer func() { _ = fsc.Close() }()
	records := store.NewRecords(fsc)
	rec, err := runRecord(ctx, logger, records, *runID)
	if err != nil {
		return err
	}
	ticketChange, err := store.NewQueue(fsc).TicketChange(ctx, *runID)
	ticketChangedUnread := err != nil
	if ticketChangedUnread {
		logger.Warn("ticketChangeUnread", "run", *runID, "err", err.Error())
	}
	var ticketChanged *dispatcher.TicketChange
	if !ticketChangedUnread && !ticketChange.At.IsZero() {
		ticketChanged = &ticketChange
	}
	plan, err := records.GetPlan(ctx, *runID)
	if err != nil && !errors.Is(err, runner.ErrRecordNotFound) {
		return err
	}
	// The set of concurrent runs is named in the PR body as information; a
	// failed read leaves it unnamed rather than holding or drafting the PR.
	planned, err := store.NewQueue(fsc).Planned(ctx)
	if err != nil {
		logger.Warn("plannedRunsUnread", "run", *runID, "err", err.Error())
		planned = nil
	}
	// The build finishing now may still be claimed, so its own row can appear
	// here; it is not a concurrent run to name.
	planned = slices.DeleteFunc(planned, func(run dispatcher.InFlight) bool {
		return run.Ticket == rec.Ticket().ID
	})
	provisional, err := store.NewQueue(fsc).ProvisionalDecisions(ctx, *runID)
	unreadProvisional := err != nil
	if unreadProvisional {
		logger.Warn("provisionalDecisionsUnread", "run", *runID, "err", err.Error())
	}
	superseded, err := store.NewQueue(fsc).SupersededPR(ctx, *runID)
	if err != nil {
		logger.Warn("supersededPRUnread", "run", *runID, "err", err.Error())
	}
	retried, err := store.NewQueue(fsc).SupersededByRetry(ctx, *runID)
	if err != nil {
		logger.Warn("supersededByRetryUnread", "run", *runID, "err", err.Error())
	}
	sum := buildSummary(logger, *summary, buildAttempt(logger, *attemptID, e), rec.Ticket(), time.Now())
	repair := runner.RebaseRepairOutcome(*gateRepair)
	failedGate := repair.GateAfter(runner.FailedGate(*checkReport))
	gateRepairNote := runner.GateRepairNote(repair, *checkReport, sum.ChecksFailed)
	sum, *loopDetail = afterGateRepair(sum, *loopDetail, repair)
	recordedPlan := planRecorded(plan)
	if len(plan.Files) == 0 && len(sum.PlanFiles) > 0 {
		plan.Files = sum.PlanFiles
	}
	changed, err := runner.Bundle{Path: *bundle, Repo: workRepo, Branch: *branch, Base: mainRef,
		RunID: e.runID}.ChangedFiles(ctx)
	if err != nil {
		logger.Warn("changedFilesUnread", "run", *runID, "err", err.Error())
	}
	checks, checksErr := runner.LoadChecksConfig(ctx, workRepo)
	if checksErr != nil {
		logger.Warn("checksFileUnread", "run", *runID, "err", checksErr.Error())
	}
	protected := protectedChange(checks, checksErr, changed)
	protected.Migrations = migrationChangeFor(ctx, logger, *runID, checks, checksErr, err, *branch, changed)
	check := prCheck{
		Protected:           protected,
		Planned:             planRecorded(plan),
		UnrecordedPlan:      !recordedPlan && len(plan.Files) > 0,
		Changed:             changed,
		Unread:              err != nil,
		OutOfPlan:           outOfPlan(checks, plan, changed),
		UnplannedGenerated:  unplannedGenerated(checks, plan, changed),
		Overlap:             planOverlap(*repository, changed, planned),
		FrontEnd:            frontEnd(logger, rec.Ticket().FrontEnd, *repository, *frontEndPaths, changed),
		Provisional:         provisional,
		ProvisionalUnread:   unreadProvisional,
		Supersedes:          superseded,
		Retried:             retried,
		TicketChanged:       ticketChanged,
		TicketChangedUnread: ticketChangedUnread,
		GateRepair:          gateRepairNote,
		Repaired:            repair == runner.RebaseRepairResolved,
	}
	verdict := decideAutoMerge(ctx, logger, *runID, *repository, store.NewAutoMergeSwitches(fsc), store.NewRewrites(fsc),
		rec.Ticket(), sum, failedGate, check)
	check.FrontEndOn = verdict.FrontEndOn
	check.Hold = verdict.Hold
	check.Rate = verdict.RateWords
	title, body, err := renderPR(string(tmpl), rec, sum, failedGate, *runURL, *loopDetail, check)
	if err != nil {
		return err
	}
	draft := draftPR(sum, check)
	reason, detail := verdict.recordedWait()
	if err := records.SetWaitReason(ctx, *runID, reason, detail); err != nil {
		logger.Warn("waitReasonNotRecorded", "run", *runID, "err", err.Error())
	}
	logger.Info("autoMergeDecided", autoMergeDecidedAttrs(verdict, *runID, draft, check)...)
	// The step outputs and the body share one file, so this error names which
	// write failed.
	if err := writeOutputs(e.output, prOutputs(title, rec.Ticket(), sum, failedGate, verdict.Merge, draft, check)); err != nil {
		return fmt.Errorf("writing the step outputs: %w", err)
	}
	return writeMultilineOutput(e.output, "body", body)
}

// afterGateRepair is sum and the pre-PR loop's report once a gate repair ended as
// repair. A resolved one passed every gate, so a build that ended with one failing
// opens ready, and its report is worded as from before the repair. What no review
// has read is prCheck.Repaired's to hold.
func afterGateRepair(sum runner.Summary, loopDetail string, repair runner.RebaseRepairOutcome) (runner.Summary, string) {
	if repair != runner.RebaseRepairResolved || (!sum.NeedsOwner && !sum.ChecksFailed) {
		return sum, loopDetail
	}
	sum.Ready, sum.FindingsOnly = sum.ChecksFailed, sum.NeedsOwner
	sum.NeedsOwner, sum.ChecksFailed = false, false
	return sum, "before the gate repair: " + loopDetail
}

// prOutputs is the single-line step outputs pr-meta reports: the title and
// branch segment, whether the PR requests auto-merge, opens as a draft and gets
// fix rounds, the PR it supersedes and whether the PR needs the owner.
func prOutputs(title string, t runner.Ticket, sum runner.Summary, failedGate string, merge, draft bool, check prCheck) map[string]string {
	return map[string]string{
		"title":          title,
		"branch_segment": t.BranchSegment(),
		"auto_merge":     strconv.FormatBool(merge),
		"draft":          strconv.FormatBool(draft),
		"fix_rounds":     strconv.FormatBool(fixRoundsEligible(t, sum, failedGate, check)),
		"superseded_pr":  supersededOutput(check.Supersedes),
		"needs_owner":    needsOwnerOutput(sum.NeedsOwner || check.Repaired || check.frontEnd() || check.checksConfigChanged() || check.Protected.Held()),
		// superseded_by_retry words the close comment, so it is set only when a PR is superseded.
		"superseded_by_retry": retriedOutput(check.Supersedes, check.Retried),
	}
}

// needsOwnerOutput is the step output marking a PR for the owner's label: a
// front-end change, a branch that changes the checks file, a protected path, a
// waiting migration or a file under .github/, a pre-open loop that ended with a
// gate still failing, or a repaired gate. Empty when none holds.
func needsOwnerOutput(needsOwner bool) string {
	if needsOwner {
		return "true"
	}
	return ""
}

// supersededOutput is the step output naming the superseded PR, empty when none.
func supersededOutput(n int) string {
	if n <= 0 {
		return ""
	}
	return strconv.Itoa(n)
}

// retriedOutput is the step output saying the superseded PR was replaced by an
// owner's retry, empty otherwise.
func retriedOutput(superseded int, retried bool) string {
	if superseded > 0 && retried {
		return "true"
	}
	return ""
}

// prCheck is what pr-meta establishes about a run's write set beyond what its
// summary claims.
type prCheck struct {
	// Planned is set when the run's plan or its build summary names a write
	// set; the zero value holds the PR.
	Planned bool
	// UnrecordedPlan is set when Planned comes only from the build summary, not
	// from a plan the run record carries; an M/L PR still holds auto-merge.
	UnrecordedPlan bool
	// Changed is the write set the branch carries, read out of its bundle.
	Changed []string
	// Protected is what Changed touches of the starting commit's protected paths
	// and of .github/.
	Protected runner.ProtectedChange
	// OutOfPlan is what Changed holds that the run's recorded plan does not
	// name and no generated entry matches, empty for a run no plan stage recorded.
	// The PR body lists it; it holds nothing.
	OutOfPlan []string
	// UnplannedGenerated is what OutOfPlan leaves out for a generated entry. The
	// PR body names it and it holds nothing.
	UnplannedGenerated []string
	// FrontEnd names what marks the change as front-end work: the ticket's label,
	// each declared path prefix the write set falls under and each front-end
	// file suffix it changes.
	FrontEnd []string
	// FrontEndOn is the project's saved Front-end changes choice; false when it
	// is off or could not be read, so front-end work waits for the owner.
	FrontEndOn bool
	// Overlap names the in-flight run whose planned write set Changed touches,
	// or "" when none does. The PR body names it as information; it holds nothing.
	Overlap string
	// Unread is set when the branch's changes could not be read, which leaves
	// the write set unknown rather than empty.
	Unread bool
	// Provisional are the decisions auto-pilot settled on the run, confirmed or not.
	Provisional []runner.Provisional
	// ProvisionalUnread is set when they could not be read, which leaves them unknown rather than none.
	ProvisionalUnread bool
	// Supersedes is the number of the PR the owner's choice replaced, zero when none.
	Supersedes int
	// Retried is set when the owner replaced it by retrying the run with a note.
	Retried bool
	// Hold is what keeps auto-merge off — the switch, its repository's choice, its
	// settings unread, or the escaped PR — with the words the PR body carries.
	Hold autoMergeHold
	// Rate is the trailing rewrite rate's standing against the guideline, in the
	// words the PR body carries. The rate is a guideline: it holds nothing.
	Rate string
	// TicketChanged is the change recorded on the run's ticket after it was
	// claimed, nil when the ticket did not change.
	TicketChanged *dispatcher.TicketChange
	// TicketChangedUnread is set when that record could not be read, which
	// leaves the change unknown rather than absent.
	TicketChangedUnread bool
	// GateRepair is the PR body's note on the gate repair, nil when none ran.
	GateRepair []string
	// Repaired is set when an agent fixed the failing gate after the build ended.
	// The PR may still be eligible to merge, and it carries the owner's label until
	// a review grades it, so a review with no verdict requests no merge.
	Repaired bool
}

// ticketChanged reports whether the run's ticket changed after it read it, or
// that the record could not be read.
func (c prCheck) ticketChanged() bool {
	return c.TicketChanged != nil || c.TicketChangedUnread
}

// ticketDrift is the note PRBody carries for the ticket change this run found,
// nil when the ticket did not change.
func (c prCheck) ticketDrift(built string) *runner.TicketDrift {
	if c.TicketChangedUnread {
		return &runner.TicketDrift{Unread: true}
	}
	if c.TicketChanged == nil {
		return nil
	}
	return &runner.TicketDrift{Lines: runner.TicketDriftLines(built, c.TicketChanged.Body)}
}

// unconfirmed reports whether auto-pilot took an option the owner has not confirmed,
// or the decisions could not be read.
func (c prCheck) unconfirmed() bool {
	return c.ProvisionalUnread || slices.ContainsFunc(c.Provisional, func(p runner.Provisional) bool { return !p.Confirmed })
}

// frontEnd reports whether the change is front-end work that waits for the
// owner: marked as front-end while the project's choice is off or unread.
func (c prCheck) frontEnd() bool {
	return len(c.FrontEnd) > 0 && !c.FrontEndOn
}

// frontEndMarks names why a front-end change waits, empty when it does not.
func (c prCheck) frontEndMarks() []string {
	if !c.frontEnd() {
		return nil
	}
	return c.FrontEnd
}

// checksConfigChanged reports whether the branch changes the checks file, or puts
// something else at its directory's path, which
// waits for the owner whatever the run's own gates did.
func (c prCheck) checksConfigChanged() bool {
	return runner.ChangesChecksConfig(c.Changed)
}

// protectedChange is what changed touches of the paths the checkout's own commit
// protects and of .github/. A list that readErr kept from being read is Unread,
// never empty, and a file under .github/ is named all the same.
func protectedChange(checks *runner.ChecksConfig, readErr error, changed []string) runner.ProtectedChange {
	return runner.ProtectedChange{Paths: checks.OwnerPaths(changed), Unread: readErr != nil}
}

// planRecorded reports whether plan names a write set to check the branch against.
func planRecorded(plan runner.PlanRecord) bool { return len(plan.Files) > 0 }

// frontEndSuffixes are the file suffixes that mark a change as front-end work.
var frontEndSuffixes = []string{".css", ".html", ".jsx", ".scss", ".svelte", ".templ", ".tsx", ".vue"}

// frontEndBodyMarker marks a front-end change in the pull request body for
// pr-review to recheck after the project's choice changes. It is the first line,
// because the screenshots job replaces everything from its own heading to the next.
const frontEndBodyMarker = "<!-- wingman:front-end -->"

// frontEnd names what marks a run as a front-end change: the ticket's label,
// each of repository's declared prefixes that changed has a file under, and
// each front-end file suffix changed. A setting that cannot be read marks every
// change, so a typo holds a PR rather than releasing it.
func frontEnd(logger *slog.Logger, labelled bool, repository, setting string, changed []string) []string {
	var marks []string
	if labelled {
		marks = append(marks, runner.FrontEndLabel)
	}
	var byRepo map[string][]string
	if setting != "" {
		if err := json.Unmarshal([]byte(setting), &byRepo); err != nil {
			logger.Warn("frontEndPathsUnreadable", "err", err.Error())
			marks = append(marks, "WINGMAN_FRONT_END_PATHS")
			byRepo = nil
		}
	}
	for repo, prefixes := range byRepo {
		if !strings.EqualFold(repo, repository) {
			continue
		}
		for _, prefix := range prefixes {
			if underPrefix(changed, prefix) {
				marks = append(marks, prefix)
			}
		}
	}
	return append(marks, frontEndSuffixesOf(changed)...)
}

// frontEndSuffixesOf is each front-end file suffix changed has, once, in the
// order first met.
func frontEndSuffixesOf(changed []string) []string {
	var found []string
	for _, file := range changed {
		suffix := strings.ToLower(path.Ext(file))
		if slices.Contains(frontEndSuffixes, suffix) && !slices.Contains(found, suffix) {
			found = append(found, suffix)
		}
	}
	return found
}

// underPrefix reports whether a file in files is prefix or sits under it. A
// prefix that names the whole repository (empty, "." or "/") matches every file,
// and "./web" is "web", so a loosely written prefix holds rather than releases.
func underPrefix(files []string, prefix string) bool {
	dir := strings.Trim(path.Clean("/"+prefix), "/")
	return slices.ContainsFunc(files, func(file string) bool {
		c := strings.TrimPrefix(path.Clean("/"+file), "/")
		return dir == "" || c == dir || strings.HasPrefix(c, dir+"/")
	})
}

// outOfPlan is what the branch's changed files hold that the plan the run
// record or the build's summary carries does not name. A run no plan stage
// recorded — an S ticket, and every run until the plan stage is switched on —
// has no trusted list to be outside of, so nothing is out of plan. A file
// checks lists as generated is not either; checks is nil when it was not read.
// The PR body lists these files and they hold nothing.
func outOfPlan(checks *runner.ChecksConfig, plan runner.PlanRecord, changed []string) []string {
	if len(plan.Files) == 0 {
		return nil
	}
	return checks.OutOfPlanFiles(changed, plan.Files)
}

// unplannedGenerated is what outOfPlan leaves out because checks lists it as
// generated.
func unplannedGenerated(checks *runner.ChecksConfig, plan runner.PlanRecord, changed []string) []string {
	if len(plan.Files) == 0 {
		return nil
	}
	return checks.UnplannedGenerated(changed, plan.Files)
}

// planOverlap names the in-flight run whose planned write set the branch's
// changed files touch, or "" when none does. The PR body names it as
// information; a shared file no longer holds admission or drafts the PR.
func planOverlap(repository string, changed []string, flight []dispatcher.InFlight) string {
	for _, run := range flight {
		// A run whose plan has not settled has no write set to be named for: an
		// unplanned run's set is unknown rather than empty.
		if run.Repo != repository || !writeSetsTouch(run.Files, changed) {
			continue
		}
		return run.Ticket
	}
	return ""
}

// writeSetsTouch reports whether a planned write set and the changed files name
// a common path.
func writeSetsTouch(planned, changed []string) bool {
	if len(planned) == 0 {
		return false
	}
	return slices.ContainsFunc(planned, func(name string) bool { return slices.Contains(changed, name) })
}

// draftPR reports whether the PR opens as a draft (FR-5): the pre-PR loop ended
// not ready on something other than its findings or a state it marks for the
// owner — a review that errored — the run's write set could not be read, or the
// run's ticket changed after it read it. An edit outside the plan, a concurrent
// run's plan touching these files and a generated file the plan does not name
// are named in the body as information and hold nothing. A run held back by its
// open findings alone, or by a gate still failing after its fix rounds, opens
// ready with them in its body.
func draftPR(sum runner.Summary, check prCheck) bool {
	return !runReady(sum) || check.Unread || check.ticketChanged()
}

// runReady reports whether the build left the run ready to open its PR: the
// checks passed and the review found nothing, the review left findings open
// and nothing else holds the run, or the loop ended red for the owner.
func runReady(sum runner.Summary) bool { return sum.Ready || sum.FindingsOnly || sum.NeedsOwner }

// ownerAttention reports whether the run's PR must wait for the owner rather
// than merge itself (FR-5): a draft — which includes a ticket that changed after
// the run read it — failing a check gate, a pre-open loop that ended red for the
// changing front-end code while the project's front-end choice is off,
// changing the checks file, a protected path, a waiting migration or a file
// under .github/, holding a provisional decision the owner has not confirmed,
// a size-M or L run with no recorded plan, or an auto-merge hold — the switch,
// its repository's choice, its settings or the escape latch. A size-S run needs
// no plan: its write set is never trusted, so the absence of one holds nothing.
// Neither the size nor the review sample holds a PR, and the rewrite rate is a
// guideline and holds nothing.
func ownerAttention(t runner.Ticket, sum runner.Summary, failedGate string, check prCheck, hold autoMergeHold) bool {
	return waitReason(sum, check, hold.Reason) != "" ||
		failedGate != "" || sum.NeedsOwner || check.checksConfigChanged() || check.Protected.Held() ||
		((!check.Planned || check.UnrecordedPlan) && t.Size != "S")
}

// waitReason is the first reason the run's PR waits for the owner, empty when
// none holds. The reasons that block a merge come first, so the merge route sees
// them whatever else holds the PR; the auto-merge hold comes last, so it names
// only a PR that would otherwise merge itself. The run's size and its place in
// the review sample name no reason: neither holds a PR.
func waitReason(sum runner.Summary, check prCheck, hold runner.WaitReason) runner.WaitReason {
	switch {
	case check.unconfirmed():
		return runner.WaitUnconfirmedDecision
	case draftPR(sum, check):
		return runner.WaitDraft
	case check.frontEnd():
		return runner.WaitFrontEnd
	}
	return hold
}

// autoMergeHold is what holds every runner PR from merging itself, with the
// words naming the switch, its settings, the repository's choice or the escaped
// PR, which the run's wait reason and its PR body carry.
type autoMergeHold struct {
	Reason runner.WaitReason
	Detail string
}

// present reports whether a hold is set.
func (h autoMergeHold) present() bool { return h.Reason != "" }

// rateWords words the rate's standing against the guideline for the PR body:
// whether it is within it, above it, or why it could not be computed. The
// rate is a guideline, so the words never say it holds the merge.
func rateWords(d dispatcher.AutoMergeDecision) string {
	switch {
	case d.WithinGuideline:
		return fmt.Sprintf(
			"the trailing rewrite rate is %s over the last %d merged PRs, within the %d%% guideline",
			d.RateText(), dispatcher.TrailingPRs, dispatcher.RateGuidelinePercent)
	case d.Reason == dispatcher.AutoMergeReasonAboveGuideline:
		return fmt.Sprintf(
			"the trailing rewrite rate is %s over the last %d merged PRs, above the %d%% guideline",
			d.RateText(), dispatcher.TrailingPRs, dispatcher.RateGuidelinePercent)
	case d.Reason == dispatcher.AutoMergeReasonTooFewMeasured:
		return fmt.Sprintf(
			"the trailing rewrite rate cannot be computed: %d of %d merged PRs are measured, or one carries an unmeasured commit",
			d.PRs, dispatcher.TrailingPRs)
	case d.Reason == dispatcher.AutoMergeReasonNoAgentLines:
		return "the trailing rewrite rate cannot be computed: the measured PRs carry no agent lines"
	}
	return "the trailing rewrite rate cannot be computed: the measured merges could not be read"
}

// recentRewrites is the store of measured PRs the rewrite rate is read from.
type recentRewrites interface {
	Recent(ctx context.Context, limit int) ([]dispatcher.Sample, error)
}

// autoMergeRate reads the trailing rewrite rate over the merged PRs and
// places it against the guideline. Evidence that cannot be read reports its own
// reason, which the PR body names and which holds nothing.
func autoMergeRate(ctx context.Context, logger *slog.Logger, runID string, r recentRewrites) dispatcher.AutoMergeDecision {
	d, err := autoMergeRateOf(ctx, r)
	if err != nil {
		logger.Warn("autoMergeEvidenceUnread", "run", runID, "err", err.Error())
	}
	return d
}

// autoMergeRateOf places r's trailing rate against the guideline, returning the
// read's error with the unread reason so a caller can log why.
func autoMergeRateOf(ctx context.Context, r recentRewrites) (dispatcher.AutoMergeDecision, error) {
	trailing, err := r.Recent(ctx, dispatcher.TrailingPRs)
	if err != nil {
		return dispatcher.AutoMergeDecision{Reason: dispatcher.AutoMergeReasonEvidenceUnread}, err
	}
	return dispatcher.AutoMergeOn(dispatcher.Evidence{Trailing: trailing}), nil
}

// rateAttrs are the rate's log attributes: the reason always, and the numbers
// only where the evidence was read.
func rateAttrs(d dispatcher.AutoMergeDecision) []any {
	attrs := []any{"reason", d.Reason}
	if d.Evaluated() {
		attrs = append(attrs, "rate", d.RateText(), "measured", d.PRs)
	}
	return attrs
}

// fixRoundsEligible reports whether the run's PR gets fix rounds after its
// review: not a front-end change waiting for the owner, not a draft, no failed
// check gate, and a recorded plan unless it is size S. Neither the run's size
// nor the review sample holds a PR any more, so a size-L or sampled PR is fixed
// like any other. It reads none of the auto-merge decision — the switch, a hold,
// the rewrite rate or an unconfirmed decision — so whether a PR is fixed and
// whether it merges itself stay separate answers.
func fixRoundsEligible(t runner.Ticket, sum runner.Summary, failedGate string, check prCheck) bool {
	return !check.frontEnd() &&
		!draftPR(sum, check) &&
		failedGate == "" &&
		(check.Planned || t.Size == "S")
}

// autoMerge reports whether the run's PR is marked eligible for auto-merge,
// which pr-review.yml acts on unless its review grades a finding high: the
// owner's switch is on and readable, its repository's choice is on, and neither
// the run nor an auto-merge hold needs the owner.
func autoMerge(switchOn bool, t runner.Ticket, sum runner.Summary, failedGate string, check prCheck, hold autoMergeHold) bool {
	return switchOn && !ownerAttention(t, sum, failedGate, check, hold)
}

// autoMergeVerdict is what pr-meta settles about auto-merge for a run's PR.
type autoMergeVerdict struct {
	// Merge is whether the PR is marked eligible for auto-merge.
	Merge bool
	// SwitchOn is the owner's switch, off where it could not be read.
	SwitchOn bool
	// Rate is the trailing rewrite rate's standing over the merged PRs.
	Rate dispatcher.AutoMergeDecision
	// RateWords is that standing in the words the PR body carries.
	RateWords string
	// Hold is what keeps auto-merge off, empty when it is on.
	Hold autoMergeHold
	// WaitReason is the run's wait reason, the first that holds.
	WaitReason runner.WaitReason
	// FrontEndOn is the project's saved Front-end changes choice, false when
	// it is off or could not be read.
	FrontEndOn bool
}

// decideAutoMerge reads the owner's settings — the switch, each repository's
// choice and the escape latch — and the rewrite rate, and decides whether the
// run's PR in repository is marked eligible for auto-merge. The switch and the
// repository's choice alone decide it: a settings read that fails, an escaped
// PR and a repository choice that is off each hold auto-merge off with their
// own words, and the rate is read for the PR body's own line and holds nothing.
func decideAutoMerge(ctx context.Context, logger *slog.Logger, runID, repository string, switches autoMergeSwitchStore, rewrites recentRewrites,
	t runner.Ticket, sum runner.Summary, failedGate string, check prCheck) autoMergeVerdict {
	setting, err := switches.Read(ctx)
	check.FrontEndOn = err == nil && setting.FrontEndOn(repository)
	hold := autoMergeHold{}
	switch {
	case err != nil:
		logger.Warn("autoMergeSettingsUnread", "run", runID, "err", settingsUnreadDetail(err))
		hold = autoMergeHold{runner.WaitAutoMergeUnread, "the auto-merge settings could not be read, so auto-merge is off"}
	case setting.Escaped.PR > 0:
		hold = autoMergeHold{runner.WaitEscapedPR, setting.Escaped.Words(repository)}
	case setting.Enabled && !setting.RepositoryOn(repository):
		hold = autoMergeHold{runner.WaitRepositoryOff, dispatcher.RepositoryOffWords}
	}
	switchOn := err == nil && setting.Enabled
	rate := autoMergeRate(ctx, logger, runID, rewrites)
	return autoMergeVerdict{
		Merge:      autoMerge(switchOn, t, sum, failedGate, check, hold),
		SwitchOn:   switchOn,
		Rate:       rate,
		RateWords:  rateWords(rate),
		Hold:       hold,
		WaitReason: waitReason(sum, check, hold.Reason),
		FrontEndOn: check.FrontEndOn,
	}
}

// recordedWait is the wait reason and detail the run's record keeps. A
// repository's choice being off is left out, as the switch being off is: the
// inbox reads both live, and a stored copy would outlast the owner turning it on.
func (v autoMergeVerdict) recordedWait() (runner.WaitReason, string) {
	if v.Hold.Reason != runner.WaitRepositoryOff {
		return v.WaitReason, v.Hold.Detail
	}
	if v.WaitReason == runner.WaitRepositoryOff {
		return "", ""
	}
	return v.WaitReason, ""
}

// attrs are the verdict's log attributes: the rate's and the guideline, then
// the merge, the switch it followed and the hold that kept it off.
func (v autoMergeVerdict) attrs() []any {
	attrs := append(rateAttrs(v.Rate), "rateGuideline", strconv.Itoa(dispatcher.RateGuidelinePercent)+"%", "autoMerge", v.Merge, "switchOn", v.SwitchOn)
	if v.Hold.present() {
		attrs = append(attrs, "hold", string(v.Hold.Reason))
	}
	return attrs
}

// autoMergeDecidedAttrs are the autoMergeDecided line's attributes: the
// verdict's, then the run and whether it falls in the review sample, which the
// line reports and nothing holds on, then what pr-meta read of its write set.
func autoMergeDecidedAttrs(v autoMergeVerdict, runID string, draft bool, check prCheck) []any {
	return append(v.attrs(), "run", runID, "sampled", runner.Sampled(runID), "draft", draft, "frontEnd", len(check.FrontEnd),
		"changed", len(check.Changed), "outOfPlan", len(check.OutOfPlan), "overlap", check.Overlap, "planned", check.Planned)
}

// buildSummary is raw parsed as attemptID's build of t, or the zero Summary when
// raw is empty or rejected, so the PR falls back to the ticket rather than
// failing to open.
func buildSummary(logger *slog.Logger, raw, attemptID string, t runner.Ticket, now time.Time) runner.Summary {
	if raw == "" {
		return runner.Summary{}
	}
	sum, err := runner.ParseSummary(raw, attemptID, t, now)
	if err != nil {
		logger.Warn("summaryRejected", "err", err.Error())
		return runner.Summary{}
	}
	return sum
}

// renderPR is the PR's title and body for rec's ticket, taken from the build's
// summary: the record gains the build's fields only after the PR opens.
// loopDetail is the pre-PR loop's report of what it left open, and check names
// what pr-meta established about the write set — an unread write set keeps it a
// draft, while out-of-plan files and other write-set notes are listed in the
// body and hold nothing; the loop's findings and a gate it marks for the owner
// are listed while the PR opens ready. The summary's own findings travel with
// it: the pre-open review's report is part of the body whether or not they kept
// it a draft.
func renderPR(tmpl string, rec runner.Record, sum runner.Summary, failedGate, runURL, loopDetail string, check prCheck) (title, body string, err error) {
	t := rec.Ticket()
	notes := append(sum.WorkflowChangesNote(), check.GateRepair...)
	notes = append(notes, migrationNotes(check.Protected.Migrations)...)
	if rec.ResumeNote != "" {
		notes = append(notes, "", "**Built again:** "+rec.ResumeNote)
	}
	body, err = runner.PRBody(tmpl, t, sum.PRSummary, failedGate, runURL, loopDetail,
		!draftPR(sum, check), check.Overlap, check.OutOfPlan, check.Unread, check.frontEndMarks(),
		(!check.Planned || check.UnrecordedPlan) && t.Size != "S", sum.ReviewFindings, sum.ReviewFindingsOmitted, sum.ReviewSecondRound,
		sum.GuardsUntested, runner.OpenFindings(sum.ReviewFindingsOpen), check.Provisional, check.Supersedes, check.Retried,
		check.Rate, check.Hold.Detail, check.ticketDrift(t.Body), check.checksConfigChanged(), check.Protected, check.UnplannedGenerated,
		notes...)
	if err != nil {
		return "", "", err
	}
	if len(check.FrontEnd) > 0 {
		body = frontEndBodyMarker + "\n" + body
	}
	return prTitle(sum, t), body, nil
}

// migrationChangeFor checks checks's migrations folder against the branch's
// changed files, holding on a read failure.
func migrationChangeFor(ctx context.Context, logger *slog.Logger, runID string, checks *runner.ChecksConfig,
	checksErr, changedErr error, branch string, changed []string) runner.MigrationChange {
	if checksErr != nil || changedErr != nil {
		return runner.MigrationChange{}
	}
	migrations, err := checks.ChangedMigrations(ctx, workRepo, mainRef, branch, changed)
	if err != nil {
		logger.Warn("migrationsUnread", "run", runID, "err", err.Error())
		migrations.Unread = true
	}
	return migrations
}

// migrationNotes are the PR body's lines naming each waiting migration and the
// statement it waits for, or why its migrations could not be checked.
func migrationNotes(c runner.MigrationChange) []string {
	if !c.Held() {
		return nil
	}
	lines := []string{"", "**Migration waits for the owner:**"}
	if c.Unread {
		lines = append(lines, "- the branch's migrations could not be checked")
	}
	for _, w := range c.Waits {
		line := "- " + codeSpan(w.Path)
		if w.Statement != "" {
			line += " — " + codeSpan(w.Statement)
		}
		lines = append(lines, line)
	}
	return lines
}

// prTitle is the subject the build committed with, or the ticket's Subject for
// a summary that carries none.
func prTitle(sum runner.Summary, t runner.Ticket) string {
	if sum.CommitSubject != "" {
		return sum.CommitSubject
	}
	return t.Subject()
}
