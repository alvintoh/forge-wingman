package runner

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/money"
)

// SecondTryEnd is how a stalled build's second try ended.
type SecondTryEnd string

// Every ending but SecondTryFinished leaves the branch holding the first try's edits.
const (
	// SecondTryFinished is a try that ended as a build does, its checks passing or not.
	SecondTryFinished SecondTryEnd = "finished"
	// SecondTryStopped is a try that stopped, whatever stopped it.
	SecondTryStopped SecondTryEnd = "stopped"
	// SecondTryWorse is a try whose edits were dropped for the first try's.
	SecondTryWorse SecondTryEnd = "worse"
	// SecondTryNotStarted is a try the run had no time for, or could not prepare.
	SecondTryNotStarted SecondTryEnd = "not-started"
)

// SecondTry is what became of the one further try a build that stalled after
// changing files is given, and what that try spent.
type SecondTry struct {
	Ended SecondTryEnd `firestore:"ended" json:"ended"`
	// Detail is why it ended so, empty for one that finished.
	Detail     string `firestore:"detail" json:"detail,omitempty"`
	Tokens     Usage  `firestore:"tokens" json:"tokens"`
	DurationMS int64  `firestore:"duration_ms" json:"duration_ms"`
}

const (
	// secondTryRoom is the least of the build stage's budget a second try starts
	// with. Under it the try would end on the budget rather than on its own work.
	secondTryRoom = 15 * time.Minute
	// secondTryDiffLimit bounds the first try's diff in the second try's prompt;
	// the agent reads the rest from its worktree.
	secondTryDiffLimit = 60 << 10
	// secondTryDetailLimit bounds SecondTry.Detail.
	secondTryDetailLimit = 512
)

// errSecondTryTime is why no second try starts.
var errSecondTryTime = fmt.Errorf("under %d minutes of the build stage's %d were left",
	int(secondTryRoom/time.Minute), int(nfr1BuildBudget/time.Minute))

// runBuildTries runs the check loop, and once more from its saved edits when it
// stalled after changing files. A second try whose edits are dropped leaves wt a
// worktree holding the first try's.
func runBuildTries(ctx context.Context, d BuildDeps, c BuildConfig, wt *Worktree, sum *Summary, rules, prompt string, msg *CommitMessage) (checkLoopEnd, error) {
	end, err := runCheckLoop(ctx, d, c, *wt, sum, rules, prompt, 1, msg)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopAgentNoProgress {
		return end, err
	}
	return runSecondTry(ctx, d, c, wt, sum, rules, prompt, end, stop, msg)
}

// runSecondTry continues a build that stalled with first and stop: a fresh agent
// session on the edits the first try left, through the same check loop and in
// what is left of the same budget. Only a try that finished returns a nil error.
// Any other returns stop with draft set to a worktree holding the first try's
// edits, so the build keeps them; an error other than stop commits nothing.
func runSecondTry(ctx context.Context, d BuildDeps, c BuildConfig, draft *Worktree, sum *Summary, rules, prompt string,
	first checkLoopEnd, stop *StopError, msg *CommitMessage) (checkLoopEnd, error) {
	wt := *draft
	// reading leaves out a nested repository the run's tests made, which the check
	// loop's own wt must go on reporting to the agent.
	reading := wt
	reading.leaveNested = sum.testsNest
	unprepared := func(why error) (checkLoopEnd, error) {
		sum.endSecondTry(d, SecondTryNotStarted, why)
		return first, stop
	}
	if err := reading.Verify(ctx); err != nil {
		return unprepared(err)
	}
	pending, err := reading.PendingFiles(ctx)
	if err != nil {
		return unprepared(err)
	}
	putBack := func(p string) bool { return isWorkflowPath(p) && !mayEditWorkflow(reading.heldWorkflows, p) }
	// The commit refuses a change it puts back whole, and names it.
	if !slices.ContainsFunc(pending, func(p string) bool { return !putBack(p) }) {
		return first, stop
	}
	if only, err := dropWorkflowChanges(ctx, d, c, reading, sum); err != nil {
		return unprepared(err)
	} else if only {
		return first, stop
	}
	firstMsg, changes, omitted := *msg, slices.Clone(sum.WorkflowChanges), sum.WorkflowFilesOmitted
	if firstMsg.Subject == "" {
		firstMsg = FallbackCommitMessage(c.Ticket, slices.DeleteFunc(pending, putBack))
	}
	saved, err := reading.saveEdits(ctx, firstMsg.Text())
	if err != nil {
		return unprepared(fmt.Errorf("saving the first try's edits: %w", err))
	}

	keepFirst := func(ended SecondTryEnd, why error) (checkLoopEnd, error) {
		sum.endSecondTry(d, ended, why)
		*msg, sum.WorkflowChanges, sum.WorkflowFilesOmitted = firstMsg, changes, omitted
		held, err := wt.openSaved(ctx, c.Repo, filepath.Join(c.TempDir, "wt-first"), saved)
		switch {
		case errors.Is(err, ErrGitTampered):
			return first, stopWith(OutcomeStopped, StopGitTampered, err)
		case err != nil:
			return first, stopWith(OutcomeInfraFailure, StopWorktree, fmt.Errorf("opening the first try's edits: %w", err))
		}
		*draft = held
		return first, stop
	}

	// With no time left these fail before a gate starts.
	deadline := sum.StartedAt.Add(nfr1BuildBudget - secondTryRoom)
	gate, output, err := checksWithin(ctx, d, wt, sum, deadline, first.round, errSecondTryTime)
	switch {
	case err != nil:
		return keepFirst(SecondTryNotStarted, err)
	case !d.Now().Before(deadline):
		return keepFirst(SecondTryNotStarted, errSecondTryTime)
	}
	reading.leaveNested = sum.testsNest
	diff, err := reading.DiffPending(ctx)
	if err != nil {
		return keepFirst(SecondTryNotStarted, err)
	}

	d.Logger.Info("secondTryStarted", "failedGate", gate)
	start, steps := d.Now(), len(sum.Steps)
	end, err := runCheckLoop(ctx, d, c, wt, sum, rules, secondTryPrompt(prompt, sum.PlanFiles, diff, detail(stop), gate, output), first.round+1, msg)
	sum.SecondTry = &SecondTry{Tokens: sumSteps(sum.Steps[steps:]), DurationMS: d.Now().Sub(start).Milliseconds()}
	if err != nil {
		return keepFirst(SecondTryStopped, err)
	}
	unchanged, err := wt.matchesBase(ctx)
	switch {
	case err != nil:
		return keepFirst(SecondTryStopped, err)
	case unchanged || (!end.ok && end.gate == ""):
		return keepFirst(SecondTryWorse, errors.New("it left no change the checks could run on"))
	case !end.ok && failsEarlier(d.ChecksConfig, end.gate, gate):
		return keepFirst(SecondTryWorse, worseChecks(end.gate, gate))
	}
	sum.endSecondTry(d, SecondTryFinished, nil)
	return end, nil
}

// endSecondTry records how the second try ended and why, keeping what it spent.
func (s *Summary) endSecondTry(d BuildDeps, ended SecondTryEnd, why error) {
	if s.SecondTry == nil {
		s.SecondTry = &SecondTry{}
	}
	s.SecondTry.Ended = ended
	if why != nil {
		s.SecondTry.Detail = truncate(strings.Join(strings.Fields(detail(why)), " "), secondTryDetailLimit)
	}
	d.Logger.Info("secondTryEnded", "ended", string(ended), "detail", truncate(s.SecondTry.Detail, logErrorLimit))
}

// failsEarlier reports whether the checks failing at gate got less far than the
// ones failing at before, empty when those all passed. Each round stops at its
// first failing gate, so a failure at an earlier one hides more. A failure
// outside the gates' order, such as run-time, counts as the earliest.
func failsEarlier(cfg *ChecksConfig, gate, before string) bool {
	if before == "" {
		return true
	}
	order := gateOrder(cfg)
	return slices.Index(order, gate) < slices.Index(order, before)
}

// gateOrder is the gates of one round of checks in the order they run.
func gateOrder(cfg *ChecksConfig) []string {
	order := []string{gateGenerate}
	if hasConfiguredGates(cfg) {
		for _, g := range cfg.Gates {
			order = append(order, g.Name)
		}
		return order
	}
	order = append(order, checkGofmt)
	for _, g := range exitGates {
		order = append(order, g.gate)
	}
	for _, s := range webSteps(false) {
		order = append(order, s.gate)
	}
	return order
}

func worseChecks(gate, before string) error {
	if before == "" {
		return fmt.Errorf("its checks failed at %s, and the first try's edits passed every check", gate)
	}
	return fmt.Errorf("its checks failed at %s, before %s where the first try's edits failed", gate, before)
}

// secondTryPrompt is the ticket's prompt, then the plan's files, why the first
// try stopped, its diff and the gate its edits fail at, if any.
func secondTryPrompt(prompt string, planFiles []string, diff, stopped, gate, output string) string {
	p := prompt + "\n\n## This is a second try\n\n" +
		"An earlier agent worked on this ticket and stopped before it finished: " + stopped + ". " +
		"Its edits are in the working tree. Continue from them: keep what is right, fix what is wrong, and finish every " +
		"acceptance criterion. Do not start over, and start editing as soon as you know what is missing."
	if len(planFiles) > 0 {
		p += "\n\n### Files the plan names\n"
		for _, f := range planFiles {
			p += "\n- " + f
		}
	}
	cut := ""
	if len(diff) > secondTryDiffLimit {
		cut = "\n\nThe diff is cut here; read the files for the rest."
	}
	diff = truncate(diff, secondTryDiffLimit)
	p += "\n\n### The edits so far\n\n" + fence(diff) + "diff\n" + diff + "\n" + fence(diff) + cut
	if gate == "" {
		return p + "\n\n### The checks\n\nEvery check passes on these edits."
	}
	output = gateOutput(output)
	return p + "\n\n### The checks\n\nThe " + gate + " check fails on these edits:\n\n" + fence(output) + "\n" + output + "\n" + fence(output)
}

// SecondTryNote is the PR body's lines saying a second try ran, how it ended and
// what it cost, none when the build needed none.
func (s Summary) SecondTryNote() []string {
	t := s.SecondTry
	if t == nil {
		return nil
	}
	const kept = ", so this holds the first try's edits: "
	note := "**Second try:** the build stopped making progress"
	switch t.Ended {
	case SecondTryFinished:
		note += ", and a fresh agent continued from its edits and finished"
	case SecondTryStopped:
		note += "; a fresh agent continued from its edits and stopped too" + kept + plainText(t.Detail)
	case SecondTryWorse:
		note += "; a fresh agent continued from its edits and left them worse" + kept + plainText(t.Detail)
	case SecondTryNotStarted:
		return []string{"", note + ", and no second try started" + kept + plainText(t.Detail)}
	}
	took := (time.Duration(t.DurationMS) * time.Millisecond).Round(time.Second)
	return []string{"", fmt.Sprintf("%s. It cost $%.2f, %d input and %d output tokens over %s, inside the run's own limits",
		note, money.FromUSD(t.Tokens.Cost).USD(), t.Tokens.Input, t.Tokens.Output, took)}
}

// validateSecondTry holds a second try to its bounds, and one that did not finish
// to a stopped run that is not ready.
func (s Summary) validateSecondTry() error {
	t := s.SecondTry
	if t == nil {
		return nil
	}
	switch t.Ended {
	case SecondTryFinished:
	case SecondTryStopped, SecondTryWorse, SecondTryNotStarted:
		if s.StopReason == "" || s.Ready {
			return errors.New("a second try that did not finish is not on a stopped run")
		}
	default:
		return errors.New("the second try's ending is not one a build reports")
	}
	if t.DurationMS < 0 || t.DurationMS > maxPhaseDuration.Milliseconds() {
		return fmt.Errorf("second try duration %d ms is out of range", t.DurationMS)
	}
	return t.Tokens.validate()
}
