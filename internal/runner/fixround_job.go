package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	// FixBundleName is the git bundle of a fix round's one commit, in the
	// artifact the round writes.
	FixBundleName = "fix.bundle"
	// FixStateName is the updated state record, in the same artifact.
	FixStateName = "fix-state.json"
)

// FixRoundInput is one fix-round job's input: the pull request's branch and head,
// the review's findings, the previous round's state (nil on a fresh loop, which
// the job starts at its own clock; a round 0 state is one a caller started
// earlier) and the directory the round's artifact is written to.
type FixRoundInput struct {
	Branch   string
	Head     string
	Findings string
	State    *FixRoundsState
	OutDir   string
}

// FixRoundResult is what a fix-round job reports to its step: the commit it made
// (empty when the round changed no file), the round the loop is at afterwards and
// the reason the loop ended there, if it did.
type FixRoundResult struct {
	Commit string
	Round  int
	// Stop is set when the loop ends at this job: FixStopBudget, FixStopCap or
	// FixStopHeadMoved with no round run, FixStopNoChange for a round that changed no file, or
	// FixStopGate for one that failed the repository's checks.
	Stop   FixStop
	Detail string
}

// ModelJobIdentity is the stop a job that runs a model makes when its
// environment holds a GitHub token or is not the owner's account: the model's
// job never holds one.
func ModelJobIdentity(id Identity) error {
	if err := id.CheckModel(); err != nil {
		return stopWith(OutcomeStopped, StopIdentityMismatch, err)
	}
	return nil
}

// FixRoundJob runs one fix round at the pull request's head from the state the
// previous round wrote and writes the round's artifact to in.OutDir: FixStateName
// always, and FixBundleName holding the round's commit when it made one. It
// pushes nothing. The identity is checked before the worktree is cut or any
// agent runs.
//
// The round's edits pass the format and generate commands and the gates of the
// checks file c.Repo's HEAD holds, or the default gates, before they are
// committed. A round that fails one ends the loop with FixStopGate: its record is
// in the state and there is no bundle.
//
// With no state it seeds one at round 0 starting at this job's clock; a round 0
// state is that same fresh loop already started, so a caller that knows when the
// loop began — the fix-round step, from the pull request — passes one and the
// wait for the review before round 1 counts against the loop's budget. Every
// round counts against the one fixRoundsBudget measured from that start, and a
// round the budget leaves no room for, or one past DefaultReviewFixRounds, ends
// the loop with a result naming FixStopBudget or FixStopCap and writes no
// artifact, as does a branch no longer at in.Head, with FixStopHeadMoved. A round that fails after dropping a workflow edit writes the state it
// was given with that edit added, and no bundle, so the pull request can still
// name it. A start ahead of this job's clock by more than FixRoundsClockSkew is
// an error, not a stop: no round may measure its budget from a time that has not
// happened. An agent, commit or worktree failure is a *StopError, and a round
// with no findings a plain error.
//
// The caller guarantees what the job does not check: the state belongs to this
// branch and head, an absent state is round 1 of a fresh loop and a round 0 state
// is one already started, and the branch exists as a local ref in c.Repo that is
// not checked out there.
func FixRoundJob(ctx context.Context, d BuildDeps, c BuildConfig, in FixRoundInput) (FixRoundResult, error) {
	if err := ModelJobIdentity(c.Identity); err != nil {
		return FixRoundResult{}, err
	}
	if in.OutDir == "" {
		return FixRoundResult{}, errors.New("a fix round needs a directory to write its artifact to")
	}
	if err := c.Ticket.Validate(); err != nil {
		return FixRoundResult{}, stopWith(OutcomeStopped, StopTicketMissing, err)
	}
	if !ValidModel(c.Model) {
		return FixRoundResult{}, stopWith(OutcomeStopped, StopModelInvalid, errors.New("model is not provider/model"))
	}
	if g, ok := d.Agent.(modelGate); ok {
		if err := gateAgentModel(g, c.Model); err != nil {
			return FixRoundResult{}, err
		}
	}
	state := seedOrContinue(d, in)
	if err := checkFixStart(state.StartedAt, d.Now()); err != nil {
		return FixRoundResult{}, err
	}
	if state.Round >= DefaultReviewFixRounds {
		return FixRoundResult{Round: state.Round, Stop: FixStopCap, Detail: fixCapDetail(DefaultReviewFixRounds)}, nil
	}
	issued := withoutDeclined(reviewPending(in.Findings), state.Declined)
	if len(issued) == 0 {
		return FixRoundResult{}, errors.New("a fix round needs findings it was not told to leave to the owner")
	}

	if _, err := fixRoundTimeout(c, state.StartedAt, d.Now()); err != nil {
		return FixRoundResult{Round: state.Round, Stop: FixStopBudget, Detail: err.Error()}, nil
	}
	_, rules, _, err := fetchRules(ctx, d, c)
	if err != nil {
		return FixRoundResult{}, err
	}
	wt, err := CheckoutWorktree(ctx, c.Repo, filepath.Join(c.TempDir, "wt"), in.Branch, in.Head)
	switch {
	case errors.Is(err, ErrBranchHeadMismatch):
		return FixRoundResult{Round: state.Round, Stop: FixStopHeadMoved, Detail: err.Error()}, nil
	case err != nil:
		return FixRoundResult{}, stopWith(OutcomeInfraFailure, StopWorktree, err)
	}
	// Last of what comes before the agent: setup alone may take ten minutes.
	removeSetup, err := prepareFixChecks(ctx, &d, c.Repo)
	if err != nil {
		return FixRoundResult{}, err
	}
	defer removeSetup()
	if d.AgentProbe != nil {
		if err := d.AgentProbe(ctx, wt.Dir); err != nil {
			return FixRoundResult{}, stopWith(OutcomeInfraFailure, StopAgentContainer, err)
		}
	}
	sum := Summary{DurationsMS: map[string]int64{}, StartedAt: d.Now()}
	// Post-open findings are ungraded by design (the specialist prompt), so the texts carry no grade to keep.
	round, sha, err := RunFixRound(ctx, d, c, wt, &sum, FixRound{
		Branch: in.Branch, Head: in.Head, Session: state.Session, Rules: rules,
		Findings: findingTexts(issued), Calls: state.Calls, StartedAt: state.StartedAt,
	})
	if errors.Is(err, ErrFixRoundsBudget) {
		return FixRoundResult{Round: state.Round, Stop: FixStopBudget, Detail: err.Error()}, nil
	}
	var failed *fixGateError
	if err != nil && !errors.As(err, &failed) {
		keepDropped(d, in.OutDir, state, sum.WorkflowChanges)
		return FixRoundResult{}, err
	}

	next := NewFixRoundsState(state.Round+1, round.Step.Round, state.StartedAt, round.Session, findingTexts(issued),
		append(slices.Clone(state.Declined), round.Declined...))
	next.Rounds = state.Rounds
	next.WorkflowChanges, next.WorkflowFilesOmitted = state.WorkflowChanges, state.WorkflowFilesOmitted
	next = next.WithRound(round).withDropped(sum.WorkflowChanges)
	if err := os.MkdirAll(in.OutDir, 0o700); err != nil {
		return FixRoundResult{}, fmt.Errorf("creating %s: %w", in.OutDir, err)
	}
	bundle := filepath.Join(in.OutDir, FixBundleName)
	if sha != "" {
		if err := wt.Bundle(ctx, bundle, in.Branch); err != nil {
			keepDropped(d, in.OutDir, state, sum.WorkflowChanges)
			return FixRoundResult{}, stopWith(OutcomeInfraFailure, StopCommit, fmt.Errorf("bundling the round's commit: %w", err))
		}
	} else if err := os.Remove(bundle); err != nil && !errors.Is(err, os.ErrNotExist) {
		// A bundle an earlier run left would be pushed as this round's commit.
		return FixRoundResult{}, fmt.Errorf("removing a stale bundle: %w", err)
	}
	if err := writeFixState(filepath.Join(in.OutDir, FixStateName), next); err != nil {
		return FixRoundResult{}, err
	}
	res := FixRoundResult{Commit: sha, Round: next.Round}
	switch {
	case failed != nil:
		res.Stop, res.Detail = FixStopGate, failed.Error()
	case sha == "":
		res.Stop, res.Detail = FixStopNoChange, fmt.Sprintf("round %d changed no file", next.Round)
	}
	return res, nil
}

// prepareFixChecks readies d for the round's checks as a build does, before any
// agent runs: the checks file of repo's HEAD, which is main's commit and never the
// pull request's branch, the Postgres image it needs and its setup command, whose
// folder the returned function removes.
func prepareFixChecks(ctx context.Context, d *BuildDeps, repo string) (removeSetup func(), err error) {
	cfg, err := LoadChecksConfig(ctx, repo)
	switch {
	case errors.Is(err, ErrChecksConfigInvalid):
		return nil, stopWith(OutcomeStopped, StopChecksConfigInvalid, err)
	case err != nil:
		return nil, stopWith(OutcomeInfraFailure, StopWorktree, err)
	}
	d.ChecksConfig = cfg
	if needsPostgres(cfg) {
		if err := pullPostgres(ctx, d.postgres.withDefaults()); err != nil {
			return nil, stopWith(OutcomeInfraFailure, StopChecksRun, err)
		}
	}
	if cfg == nil || cfg.Setup == nil {
		return func() {}, nil
	}
	head, err := HeadSHA(ctx, repo)
	if err != nil {
		return nil, stopWith(OutcomeInfraFailure, StopChecksRun, err)
	}
	remove, err := runSetup(ctx, *d, head, *cfg.Setup)
	if err != nil {
		return nil, stopWith(OutcomeInfraFailure, StopChecksRun, err)
	}
	return func() {
		if err := remove(); err != nil {
			d.Logger.Warn("setupFolderNotRemoved", "err", truncate(err.Error(), logErrorLimit))
		}
	}, nil
}

// keepDropped writes state with the workflow edits a failed round dropped, when
// it dropped any. A failure to write is only logged: the round's own error is the
// one to report.
func keepDropped(d BuildDeps, dir string, state FixRoundsState, changes []WorkflowChange) {
	if len(changes) == 0 {
		return
	}
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		err = writeFixState(filepath.Join(dir, FixStateName), state.withDropped(changes))
	}
	if err != nil {
		d.Logger.Error("workflowChangesUnrecorded", "count", len(changes), "error", err.Error())
	}
}

// seedOrContinue is the state the round runs from: the previous round's, with its
// last round's record filled from the review that followed it, or a new one
// starting at this job's clock at round 0 when there is none.
func seedOrContinue(d BuildDeps, in FixRoundInput) FixRoundsState {
	if in.State == nil {
		return NewFixRoundsState(0, 0, d.Now(), "", nil, nil)
	}
	return in.State.WithReview(in.Findings)
}

// checkFixStart refuses a loop start further ahead of this job's clock than
// FixRoundsClockSkew, which no budget can be measured from. It is an error rather
// than a budget stop, so the run fails on the record instead of handing the pull
// request to the owner as a loop that ran out of time.
func checkFixStart(started, now time.Time) error {
	if started.After(now.Add(FixRoundsClockSkew)) {
		return fmt.Errorf("%w: no budget is measured from a start this job has not reached", errFixRoundStart)
	}
	return nil
}

// gateAgentModel is the stop for a model the agent's harness cannot serve: a
// harness lacking its key as a missing credential, any other as an invalid model.
func gateAgentModel(g modelGate, model string) error {
	err := g.Gate(model)
	var notReady *harnessNotReadyError
	switch {
	case errors.As(err, &notReady):
		return stopWith(OutcomeStopped, StopCredentialAbsent, err)
	case err != nil:
		return stopWith(OutcomeStopped, StopModelInvalid, err)
	}
	return nil
}

// writeFixState writes s to path owner-only, after reading it back through the
// parser the next job uses, so a record that job would reject is never left for
// it.
func writeFixState(path string, s FixRoundsState) error {
	raw, err := json.Marshal(s)
	if err != nil {
		return fmt.Errorf("encoding the fix-round state: %w", err)
	}
	if _, err := ParseFixRoundsState(string(raw)); err != nil {
		return err
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return fmt.Errorf("writing the fix-round state: %w", err)
	}
	return nil
}
