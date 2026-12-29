package runner

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const droppedCI = ".github/workflows/ci.yml"

// workflowFixJob is a fix-round job on a repository whose ci.yml holds content.
func workflowFixJob(t *testing.T, content string, edit func(dir string) error) fixJob {
	t.Helper()
	j := newFixJob(t, &fakeAgent{events: fixEvents(""), edit: edit})
	mustGit(t, j.repo, "checkout", "-q", fixBranch)
	writeWorkflowFile(t, j.repo, droppedCI, content)
	commitAll(t, j.repo, "workflow")
	j.head = strings.TrimSpace(mustGit(t, j.repo, "rev-parse", "HEAD"))
	mustGit(t, j.repo, "checkout", "-q", "--detach")
	j.in.Head = j.head
	return j
}

func stoppedOnWorkflow(t *testing.T, err error) {
	t.Helper()
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopWorkflowChange {
		t.Fatalf("err = %v, want the workflow-change stop", err)
	}
}

func TestDroppedWorkflowEditsAreCarriedThroughEveryRound(t *testing.T) {
	var state *FixRoundsState
	want := []WorkflowChange{
		{Path: ".github/workflows/a.yml", Lines: []string{"+on: a"}},
		{Path: ".github/workflows/b.yml", Lines: []string{"+on: b"}},
	}
	// The third round makes the first round's edit again, which is named once.
	for i, name := range []string{"a", "b", "a"} {
		j := workflowFixJob(t, "on: push\n", nil)
		j.agent.edit = func(dir string) error {
			writeWorkflowFile(t, dir, ".github/workflows/"+name+".yml", "on: "+name+"\n")
			return os.WriteFile(filepath.Join(dir, "fix.go"), []byte("package x\n"), 0o600)
		}
		j.in.State = state
		res, err := j.run()
		if err != nil || res.Commit == "" {
			t.Fatalf("round %d: %+v, %v, want its other change committed", i+1, res, err)
		}
		next := readFixState(t, j.in.OutDir)
		state = &next
	}
	if state.Round != 3 || !equalChanges(state.WorkflowChanges, want) || state.WorkflowFilesOmitted != 0 {
		t.Fatalf("round %d carries %+v and %d omitted, want %+v", state.Round, state.WorkflowChanges, state.WorkflowFilesOmitted, want)
	}
}

func equalChanges(a, b []WorkflowChange) bool {
	return slices.EqualFunc(a, b, func(x, y WorkflowChange) bool {
		return x.Path == y.Path && x.Omitted == y.Omitted && slices.Equal(x.Lines, y.Lines)
	})
}

func TestAStoppedRoundRecordsTheWorkflowEditItDropped(t *testing.T) {
	for name, tt := range map[string]struct {
		content, file, edit, want string
	}{
		"the round changed nothing else":    {"on: push\n", droppedCI, "on: pull_request\n", "+on: pull_request"},
		"the edit came back as it was made": {"on: push\r\n", ".gitattributes", "*.yml text\n", "(changed as the round was committed, so the whole round was dropped)"},
	} {
		t.Run(name, func(t *testing.T) {
			j := workflowFixJob(t, tt.content, edit(tt.file, tt.edit))
			earlier := WorkflowChange{Path: ".github/workflows/a.yml", Lines: []string{"+on: a"}}
			prev := NewFixRoundsState(1, 1, j.now, "ses_0", []string{findingRetry}, nil).
				WithRound(ReviewFixRound{Step: Step{Phase: PhaseFix, Round: 1}, Findings: []string{findingRetry}, Commit: "c1"}).
				withDropped([]WorkflowChange{earlier})
			j.in.State = &prev
			_, err := j.run()
			stoppedOnWorkflow(t, err)
			if files := artifactFiles(t, j.in.OutDir); !slices.Equal(files, []string{FixStateName}) {
				t.Fatalf("wrote %v, want the state alone", files)
			}
			got := readFixState(t, j.in.OutDir)
			if got.Round != 1 || got.Calls != 1 || len(got.Rounds) != 1 {
				t.Errorf("state = %+v, want the round it was given, not one more", got)
			}
			if len(got.WorkflowChanges) != 2 || got.WorkflowChanges[0].Path != earlier.Path ||
				got.WorkflowChanges[1].Path != droppedCI || !slices.Contains(got.WorkflowChanges[1].Lines, tt.want) {
				t.Errorf("dropped = %+v, want the earlier edit, then %s with %q", got.WorkflowChanges, droppedCI, tt.want)
			}
		})
	}
}

// An earlier round's edit must not make a round that changes nothing read as one that dropped
// its only change.
func TestAnEarlierRoundsDropDoesNotStopALaterRound(t *testing.T) {
	j := workflowFixJob(t, "on: push\n", nil)
	prev := NewFixRoundsState(1, 1, j.now, "ses_0", []string{findingRetry}, nil).
		withDropped([]WorkflowChange{{Path: droppedCI, Lines: []string{"+x"}}})
	j.in.State = &prev
	res, err := j.run()
	if err != nil || res.Stop != FixStopNoChange {
		t.Fatalf("result = %+v, %v, want a round that changed no file", res, err)
	}
	if got := readFixState(t, j.in.OutDir); len(got.WorkflowChanges) != 1 {
		t.Fatalf("dropped = %+v, want the earlier edit kept", got.WorkflowChanges)
	}
}

func TestAFailedRoundThatDroppedNothingWritesNoState(t *testing.T) {
	j := newFixJob(t, fixAgent())
	j.agent.err = errors.New("boom")
	if _, err := j.run(); err == nil {
		t.Fatal("the round passed, want its agent's failure")
	}
	if files := artifactFiles(t, j.in.OutDir); len(files) != 0 {
		t.Fatalf("wrote %v, want nothing", files)
	}
}

func TestTheLargestDroppedStateIsOneTheNextRoundReads(t *testing.T) {
	var state = NewFixRoundsState(0, 0, newFixJob(t, fixAgent()).now, "", nil, nil)
	for round := range DefaultReviewFixRounds {
		var changes []WorkflowChange
		for i := range 2 * maxWorkflowChanges {
			c := WorkflowChange{Path: fmt.Sprintf("%s/%d-%d-%s", workflowsDir, round, i, strings.Repeat("é", maxPathBytes))}
			for range 2 * maxWorkflowLines {
				c.Lines = append(c.Lines, capLine("+"+strings.Repeat("é", maxDriftLineBytes)))
			}
			changes = append(changes, c)
		}
		sum := Summary{}
		sum.addWorkflowChanges(changes)
		state = state.withDropped(sum.WorkflowChanges)
	}
	if err := writeFixState(filepath.Join(t.TempDir(), FixStateName), state); err != nil {
		t.Fatal(err)
	}
	if len(state.WorkflowChanges) != maxWorkflowChanges || state.WorkflowFilesOmitted != 2*maxWorkflowChanges {
		t.Fatalf("%d files named and %d omitted, want %d and the most one round left out", len(state.WorkflowChanges), state.WorkflowFilesOmitted, maxWorkflowChanges)
	}
}

func TestFilesPastTheCapAreCountedOnceWhenDroppedAgain(t *testing.T) {
	var changes []WorkflowChange
	for i := range maxWorkflowChanges + 5 {
		changes = append(changes, WorkflowChange{Path: fmt.Sprintf("%s/%d.yml", workflowsDir, i), Lines: []string{"+x"}})
	}
	state := FixRoundsState{}.withDropped(changes).withDropped(changes)
	if state.WorkflowFilesOmitted != 5 || !strings.Contains(state.WorkflowChangesNote(), "at least 5 more files") {
		t.Fatalf("%d omitted, want at least 5 named:\n%s", state.WorkflowFilesOmitted, state.WorkflowChangesNote())
	}
}

func TestAnEditTooLongToQuoteIsStillNamedOnceWhenMadeAgain(t *testing.T) {
	long := WorkflowChange{Path: droppedCI}
	for i := range maxWorkflowLines + 10 {
		long.Lines = append(long.Lines, fmt.Sprintf("+%d", i))
	}
	var round Summary
	round.addWorkflowChanges([]WorkflowChange{long})
	state := FixRoundsState{}.withDropped(round.WorkflowChanges).withDropped(round.WorkflowChanges)
	if got := state.WorkflowChanges; len(got) != 1 || len(got[0].Lines) != maxWorkflowLines || got[0].Omitted != 10 {
		t.Fatalf("%d lines and %d omitted, want %d and 10", len(got[0].Lines), got[0].Omitted, maxWorkflowLines)
	}
	other := WorkflowChange{Path: droppedCI, Lines: []string{"+other"}, Omitted: 3}
	if got := state.withDropped([]WorkflowChange{other}).WorkflowChanges[0]; got.Omitted != 14 {
		t.Fatalf("%d omitted after a different edit, want the 10, its 3 and its 1 line past the cap", got.Omitted)
	}
}

func TestParseFixRoundsStateRefusesDropsNoRoundWrites(t *testing.T) {
	valid := NewFixRoundsState(0, 0, newFixJob(t, fixAgent()).now, "", nil, nil)
	for name, tt := range map[string]struct {
		changes []WorkflowChange
		omitted int
	}{
		"a path elsewhere":     {[]WorkflowChange{{Path: "main.go"}}, 0},
		"a control character":  {[]WorkflowChange{{Path: droppedCI, Lines: []string{"+\x1b[2J"}}}, 0},
		"a line over its cap":  {[]WorkflowChange{{Path: droppedCI, Lines: []string{strings.Repeat("x", maxDriftLineBytes+10)}}}, 0},
		"lines over their cap": {[]WorkflowChange{{Path: droppedCI, Lines: slices.Repeat([]string{"+x"}, maxWorkflowLines+1)}}, 0},
		"files over their cap": {slices.Repeat([]WorkflowChange{{Path: droppedCI}}, maxWorkflowChanges+1), 0},
		"a negative count":     {nil, -1},
	} {
		s := valid
		s.WorkflowChanges, s.WorkflowFilesOmitted = tt.changes, tt.omitted
		raw, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ParseFixRoundsState(string(raw)); !errors.Is(err, ErrFixRoundsState) {
			t.Errorf("%s: err = %v, want it refused", name, err)
		}
	}
}
