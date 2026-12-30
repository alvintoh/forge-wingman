package dispatcher

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const minutesRunURL = "https://github.com/octo/private/actions/runs/42"

// refusedAt is a refusal earlier on pollAt's day, and minutesReset its month's end.
var (
	refusedAt    = pollAt.Add(-time.Hour)
	minutesReset = time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
)

func minutesConfig(repos ...string) Config {
	c := buildConfig
	c.Repos = repos
	return c
}

// refusedRun is a completed workflow run GitHub refused a job of.
func refusedRun() RunInfo {
	return RunInfo{Status: "completed", Conclusion: "failure", MinutesRefused: true, RefusedAt: refusedAt}
}

// octoPause is an active pause last tried at triedAt.
func octoPause(triedAt time.Time) GitHubMinutesPause {
	return GitHubMinutesPause{Account: "octo", PausedAt: triedAt, Until: minutesReset, LastProbeAt: triedAt}
}

func minutesRun(id string) StageRun {
	return StageRun{RunID: id, Ticket: id, Repo: "octo/private", WorkflowRunURL: minutesRunURL}
}

func pollMinutes(t *testing.T, d Deps) {
	t.Helper()
	if _, err := Poll(context.Background(), d, minutesConfig("octo/private", "octo/public", "other/private")); err != nil {
		t.Fatal(err)
	}
}

func TestMayProbeAllowsOneTryPerUTCDayUntilTheReset(t *testing.T) {
	late := time.Date(2026, 9, 27, 23, 50, 0, 0, time.UTC)
	p := octoPause(late)
	for name, tt := range map[string]struct {
		at   time.Time
		want bool
	}{
		"the same UTC day":  {late.Add(5 * time.Minute), false},
		"the next UTC day":  {late.Add(10 * time.Minute), true},
		"the reset":         {minutesReset, false},
		"a year on the day": {late.AddDate(1, 0, 0), false},
	} {
		if got := p.MayProbe(tt.at); got != tt.want {
			t.Errorf("%s: MayProbe = %v, want %v", name, got, tt.want)
		}
	}
}

func TestPollSettlesRefusedRunsAndPausesTheirAccountWithOneNotice(t *testing.T) {
	one, two := minutesRun("FRG-1"), minutesRun("FRG-2")
	q := &fakeQueue{claimedRuns: []StageRun{one, two}, ticketState: "state-1"}
	minutes, notices, tickets := &fakeMinutes{}, &fakeNotices{}, &fakeTicketStates{}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.Runs = &fakeWorkflowRuns{infos: map[string]RunInfo{minutesRunURL: refusedRun()}}
	d.Minutes, d.Notices, d.TicketStates = minutes, notices, tickets
	pollMinutes(t, d)
	if len(q.settledEnded) != 2 || q.settledEnded[0].run != one || q.settledEnded[0].reason != runner.StopGitHubMinutes ||
		!strings.Contains(q.settledEnded[0].detail, "minutes are used up or a payment failed") {
		t.Fatalf("settled = %+v, want both runs stopped for minutes", q.settledEnded)
	}
	if len(tickets.restored) != 2 || tickets.restored[0].ticket != "FRG-1" || tickets.restored[0].state != "state-1" {
		t.Fatalf("restored = %+v, want each ticket put back", tickets.restored)
	}
	want := GitHubMinutesPause{Account: "octo", PausedAt: pollAt, Until: minutesReset, LastProbeAt: refusedAt}
	if !reflect.DeepEqual(minutes.pauses, []GitHubMinutesPause{want}) {
		t.Fatalf("pauses = %+v, want %+v", minutes.pauses, want)
	}
	if len(notices.raised) != 1 || !notices.raised[0].Until.Equal(minutesReset) ||
		!strings.Contains(notices.raised[0].Detail, "minutes are used up or a payment failed for octo") ||
		!strings.Contains(notices.raised[0].Detail, "2026-10-01") {
		t.Fatalf("notices = %+v, want one saying why and until when", notices.raised)
	}
}

func TestPollPausesFromTheRefusalNotFromThePollThatReadsIt(t *testing.T) {
	endOfMonth := time.Date(2026, 10, 31, 23, 58, 0, 0, time.UTC)
	for name, tt := range map[string]struct {
		now       time.Time
		refusedAt time.Time
		want      time.Time
	}{
		"read before the reset":         {endOfMonth.Add(time.Minute), endOfMonth, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
		"read after the reset":          {endOfMonth.Add(7 * time.Minute), endOfMonth, time.Time{}},
		"no refusal time given":         {endOfMonth, time.Time{}, time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
		"a refusal time in the future":  {endOfMonth, endOfMonth.AddDate(1, 0, 0), time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)},
		"december resets in next year":  {time.Date(2026, 12, 9, 0, 0, 0, 0, time.UTC), time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
		"the reset instant is not held": {time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), endOfMonth, time.Time{}},
	} {
		t.Run(name, func(t *testing.T) {
			info := refusedRun()
			info.RefusedAt = tt.refusedAt
			q, minutes := &fakeQueue{claimedRuns: []StageRun{minutesRun("FRG-1")}}, &fakeMinutes{}
			d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
			d.Now = func() time.Time { return tt.now }
			d.Runs, d.Minutes = &fakeWorkflowRuns{infos: map[string]RunInfo{minutesRunURL: info}}, minutes
			pollMinutes(t, d)
			if len(q.settledEnded) != 1 || q.settledEnded[0].reason != runner.StopGitHubMinutes {
				t.Fatalf("settled = %+v, want the run stopped for minutes either way", q.settledEnded)
			}
			if tt.want.IsZero() {
				if minutes.started != 0 {
					t.Fatalf("pauses started = %d, want none once the reset passed", minutes.started)
				}
				return
			}
			if len(minutes.pauses) != 1 || !minutes.pauses[0].Until.Equal(tt.want) {
				t.Fatalf("pauses = %+v, want one until %v", minutes.pauses, tt.want)
			}
		})
	}
}

func TestPollSettlesAnotherEndingWithItsOwnReasonAndPausesNothing(t *testing.T) {
	q, minutes := &fakeQueue{claimedRuns: []StageRun{minutesRun("FRG-1")}}, &fakeMinutes{}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.Runs = &fakeWorkflowRuns{infos: map[string]RunInfo{minutesRunURL: {Status: "completed", Conclusion: "cancelled", PROpened: true}}}
	d.Minutes = minutes
	pollMinutes(t, d)
	if len(q.settledEnded) != 1 || q.settledEnded[0].reason != runner.StopWorkflowEnded ||
		!strings.Contains(q.settledEnded[0].detail, "ended as cancelled") || !strings.Contains(q.settledEnded[0].detail, "pull request is open") {
		t.Fatalf("settled = %+v, want workflow-ended naming the ending and the pull request", q.settledEnded)
	}
	if len(minutes.pauses) != 0 {
		t.Fatalf("pauses = %+v, want none", minutes.pauses)
	}
}

func TestPollLeavesAnUnfinishedOrUnreadableRunAlone(t *testing.T) {
	for name, runs := range map[string]*fakeWorkflowRuns{
		"queued":      {infos: map[string]RunInfo{minutesRunURL: {Status: "queued"}}},
		"in progress": {infos: map[string]RunInfo{minutesRunURL: {Status: "in_progress"}}},
		"unreadable":  {infoErr: map[string]error{minutesRunURL: errors.New("forbidden")}},
	} {
		q := &fakeQueue{claimedRuns: []StageRun{minutesRun("FRG-1")}}
		d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
		d.Runs = runs
		pollMinutes(t, d)
		if len(q.settledEnded) != 0 {
			t.Errorf("%s: settled = %+v, want the run left alone", name, q.settledEnded)
		}
	}
}

func TestPollHoldsOnlyThePausedAccountsPrivateRepositories(t *testing.T) {
	candidates := []Candidate{
		{RunID: "FRG-1", Repo: "octo/private", Size: "S", Private: true},
		{RunID: "FRG-2", Repo: "octo/public", Size: "S"},
		{RunID: "FRG-3", Repo: "other/private", Size: "S", Private: true},
	}
	for name, tt := range map[string]struct {
		minutes *fakeMinutes
		want    []string
	}{
		"one account paused": {&fakeMinutes{pauses: []GitHubMinutesPause{octoPause(refusedAt)}}, []string{"FRG-2", "FRG-3"}},
		"unreadable pauses":  {&fakeMinutes{readErr: errors.New("unavailable")}, []string{"FRG-2"}},
	} {
		t.Run(name, func(t *testing.T) {
			q := &fakeQueue{candidates: slices.Clone(candidates)}
			d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
			d.Minutes = tt.minutes
			pollMinutes(t, d)
			if !slices.Equal(q.claimed, tt.want) {
				t.Fatalf("claimed = %v, want %v", q.claimed, tt.want)
			}
		})
	}
}

func TestPollTriesOnePrivateBuildADay(t *testing.T) {
	const tryURL = "https://github.com/octo/private/actions/runs/7"
	candidates := []Candidate{
		{RunID: "FRG-1", Repo: "octo/private", Size: "S", Private: true},
		{RunID: "FRG-2", Repo: "octo/private", Size: "S", Private: true},
	}
	minutes := &fakeMinutes{pauses: []GitHubMinutesPause{octoPause(pollAt.Add(-24 * time.Hour))}}
	for i, want := range [][]string{{"FRG-1"}, nil} {
		q := &fakeQueue{candidates: slices.Clone(candidates)}
		d := pollDeps(fakeSource{}, q, &fakeWorkflow{url: tryURL})
		d.Minutes = minutes
		pollMinutes(t, d)
		if !slices.Equal(q.claimed, want) {
			t.Fatalf("poll %d claimed %v, want %v", i+1, q.claimed, want)
		}
	}
	want := octoPause(pollAt)
	want.PausedAt, want.ProbeRepo, want.ProbeRunID, want.ProbeRunURL = pollAt.Add(-24*time.Hour), "octo/private", "FRG-1", tryURL
	if !reflect.DeepEqual(minutes.probes, []GitHubMinutesPause{want}) {
		t.Fatalf("tries recorded = %+v, want %+v", minutes.probes, want)
	}
}

func TestPollRecordsATryAtItsClaimSoAJobStartedDuringTheDispatchCounts(t *testing.T) {
	minutes := &fakeMinutes{pauses: []GitHubMinutesPause{octoPause(pollAt.Add(-24 * time.Hour))}}
	w := &fakeWorkflow{url: minutesRunURL}
	d := pollDeps(fakeSource{}, &fakeQueue{candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/private", Size: "S", Private: true}}}, w)
	now := pollAt
	d.Now = func() time.Time { now = now.Add(time.Second); return now }
	d.Minutes = minutes
	pollMinutes(t, d)
	if len(w.claims) != 1 || len(minutes.probes) != 1 || !minutes.probes[0].LastProbeAt.Equal(w.claims[0].ClaimedAt) {
		t.Fatalf("claims %+v, tries %+v, want the try recorded at its claim", w.claims, minutes.probes)
	}
}

func TestPollTriesAStoppedRunWhenItIsTheOnlyPrivateTicket(t *testing.T) {
	open := Issue{StateType: "started"}
	held := Issue{StateType: "started", Labels: []string{holdTicketLabel}}
	for name, tt := range map[string]struct {
		first   Issue
		triedAt time.Time
		want    []string
	}{
		"the first of two":           {open, pollAt.Add(-24 * time.Hour), []string{"FRG-1"}},
		"held, so the next":          {held, pollAt.Add(-24 * time.Hour), []string{"FRG-2"}},
		"completed, so the next":     {Issue{StateType: stateTypeCompleted}, pollAt.Add(-24 * time.Hour), []string{"FRG-2"}},
		"cancelled, so the next":     {Issue{StateType: stateTypeCanceled}, pollAt.Add(-24 * time.Hour), []string{"FRG-2"}},
		"already tried today, so no": {open, refusedAt, nil},
	} {
		t.Run(name, func(t *testing.T) {
			tt.first.ID = "FRG-1"
			q := &fakeQueue{minutesStopped: []StageRun{minutesRun("FRG-1"), minutesRun("FRG-2")}}
			minutes := &fakeMinutes{pauses: []GitHubMinutesPause{octoPause(tt.triedAt)}}
			d := pollDeps(fakeSource{issues: []Issue{tt.first, {ID: "FRG-2", StateType: "started"}}}, q, &fakeWorkflow{})
			d.Runs, d.Minutes = &fakeWorkflowRuns{infos: map[string]RunInfo{minutesRunURL: refusedRun()}}, minutes
			pollMinutes(t, d)
			var resumed []string
			for _, call := range q.resumed {
				resumed = append(resumed, call.runID)
			}
			if !slices.Equal(resumed, tt.want) || !slices.Equal(q.claimed, tt.want) || len(minutes.probes) != len(tt.want) {
				t.Fatalf("resumed %v, claimed %v, tries %+v, want %v", resumed, q.claimed, minutes.probes, tt.want)
			}
		})
	}
}

func TestPollEndsAPauseOnlyOnceAJobOfItsTryStarted(t *testing.T) {
	tried := pollAt.Add(-20 * time.Minute)
	for name, tt := range map[string]struct {
		info RunInfo
		err  error
		ends bool
	}{
		"a job started":                       {RunInfo{Status: "in_progress", LastJobStart: tried.Add(time.Minute)}, nil, true},
		"in progress, no job past the ticket": {RunInfo{Status: "in_progress"}, nil, false},
		"only jobs kept from before the try":  {RunInfo{Status: "in_progress", LastJobStart: tried.Add(-time.Hour)}, nil, false},
		"refused after a job started":         {RunInfo{Status: "completed", LastJobStart: tried.Add(time.Minute), MinutesRefused: true}, nil, false},
		"unreadable":                          {RunInfo{}, errors.New("forbidden"), false},
	} {
		t.Run(name, func(t *testing.T) {
			p := octoPause(tried)
			p.ProbeRepo, p.ProbeRunID, p.ProbeRunURL = "octo/private", "FRG-1", minutesRunURL
			minutes, notices := &fakeMinutes{pauses: []GitHubMinutesPause{p}}, &fakeNotices{}
			runs := &fakeWorkflowRuns{infos: map[string]RunInfo{minutesRunURL: tt.info}}
			if tt.err != nil {
				runs.infoErr = map[string]error{minutesRunURL: tt.err}
			}
			q := &fakeQueue{candidates: []Candidate{{RunID: "FRG-2", Repo: "octo/private", Size: "S", Private: true}}}
			d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
			d.Runs, d.Minutes, d.Notices = runs, minutes, notices
			pollMinutes(t, d)
			if ended := len(minutes.pauses) == 0; ended != tt.ends || slices.Contains(notices.cleared, "github-minutes-octo") != tt.ends || (len(q.claimed) == 1) != tt.ends {
				t.Fatalf("pauses %+v, notices cleared %v, claimed %v, want ended %v", minutes.pauses, notices.cleared, q.claimed, tt.ends)
			}
		})
	}
}

func TestPollResumesEveryStoppedRunOnceThePauseExpired(t *testing.T) {
	const saved = "https://github.com/octo/private/actions/runs/50"
	expired := octoPause(pollAt.Add(-48 * time.Hour))
	expired.Until = pollAt
	minutes, notices := &fakeMinutes{pauses: []GitHubMinutesPause{expired}}, &fakeNotices{}
	one, two, held := minutesRun("FRG-1"), minutesRun("FRG-2"), minutesRun("FRG-3")
	one.WorkflowRunURL = saved
	q := &fakeQueue{minutesStopped: []StageRun{one, two, held, minutesRun("FRG-undelegated")}}
	w := &fakeWorkflow{}
	d := pollDeps(fakeSource{issues: []Issue{
		{ID: "FRG-1", StateType: "started"}, {ID: "FRG-2", StateType: "started"},
		{ID: "FRG-3", StateType: "started", Labels: []string{holdTicketLabel}},
	}}, q, w)
	later := pollAt.Add(time.Hour)
	d.Runs = &fakeWorkflowRuns{
		infos: map[string]RunInfo{saved: {Status: "completed", MinutesRefused: true, ModelSucceeded: true}, minutesRunURL: refusedRun()},
		artifacts: map[string][]RunArtifact{
			saved: {{Name: "runner", ExpiresAt: later}, {Name: "bundle", ExpiresAt: later}},
		},
	}
	d.Minutes, d.Notices = minutes, notices
	pollMinutes(t, d)
	if len(minutes.pauses) != 0 || !slices.Contains(notices.cleared, "github-minutes-octo") {
		t.Fatalf("pauses %+v, notices cleared %v, want the expired pause gone", minutes.pauses, notices.cleared)
	}
	want := []resumeMinutesCall{{runID: "FRG-1", rerunURL: saved}, {runID: "FRG-2", note: minutesRebuildNotBuilt}}
	if !slices.Equal(q.resumed, want) {
		t.Fatalf("resumed = %+v, want %+v", q.resumed, want)
	}
	if len(w.claims) != 2 || w.claims[0].ResumeURL != saved || w.claims[1].ResumeURL != "" {
		t.Fatalf("dispatched = %+v, want the first continued and the second built", w.claims)
	}
}

func TestRebuildNoteSaysWhyARunCannotContinue(t *testing.T) {
	later := pollAt.Add(time.Hour)
	built := RunInfo{Status: "completed", ModelSucceeded: true}
	artifacts := func(expires time.Time, names ...string) []RunArtifact {
		var out []RunArtifact
		for _, name := range names {
			out = append(out, RunArtifact{Name: name, ExpiresAt: expires})
		}
		return out
	}
	for name, tt := range map[string]struct {
		info      RunInfo
		artifacts []RunArtifact
		stage     string
		want      string
	}{
		"bundle kept":                      {built, artifacts(later, "runner", "bundle"), "", ""},
		"plan kept":                        {built, artifacts(later, "runner", "plan"), StagePlan, ""},
		"plan missing":                     {built, artifacts(later, "runner", "bundle"), StagePlan, minutesRebuildUnavailable},
		"bundle missing":                   {built, artifacts(later, "runner"), "", minutesRebuildUnavailable},
		"nothing changed":                  {RunInfo{Status: "completed", ModelSucceeded: true, CheckSkipped: true}, artifacts(later, "runner"), "", ""},
		"runner missing":                   {built, artifacts(later, "bundle"), "", minutesRebuildUnavailable},
		"past its expiry":                  {built, artifacts(pollAt, "runner", "bundle"), "", minutesRebuildUnavailable},
		"marked expired":                   {built, []RunArtifact{{Name: "runner", ExpiresAt: later}, {Name: "bundle", ExpiresAt: later, Expired: true}}, "", minutesRebuildUnavailable},
		"refused before a build":           {RunInfo{Status: "completed"}, artifacts(later, "runner"), "", minutesRebuildNotBuilt},
		"running again":                    {RunInfo{Status: "in_progress"}, nil, "", ""},
		"pull request open, nothing saved": {RunInfo{Status: "completed", ModelSucceeded: true, PROpened: true}, nil, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			runs := &fakeWorkflowRuns{infos: map[string]RunInfo{minutesRunURL: tt.info}, artifacts: map[string][]RunArtifact{minutesRunURL: tt.artifacts}}
			d := pollDeps(fakeSource{}, &fakeQueue{}, &fakeWorkflow{})
			d.Runs = runs
			run := minutesRun("FRG-1")
			run.Stage = tt.stage
			if got, err := rebuildNote(context.Background(), d, run, pollAt); err != nil || got != tt.want {
				t.Fatalf("note = %q, %v, want %q", got, err, tt.want)
			}
		})
	}
}

// resumable is a run stopped after its build, whose saved result expires at.
func resumable(expires time.Time) *fakeWorkflowRuns {
	return &fakeWorkflowRuns{
		infos:     map[string]RunInfo{minutesRunURL: {Status: "completed", ModelSucceeded: true, MinutesRefused: true}},
		artifacts: map[string][]RunArtifact{minutesRunURL: {{Name: "runner", ExpiresAt: expires}, {Name: "bundle", ExpiresAt: expires}}},
	}
}

func TestPollLeavesAStoppedRunItCannotReadForTheNextPoll(t *testing.T) {
	unread := errors.New("bad gateway")
	for name, breakRead := range map[string]func(*fakeWorkflowRuns){
		"the run":       func(r *fakeWorkflowRuns) { r.infoErr = map[string]error{minutesRunURL: unread} },
		"its artifacts": func(r *fakeWorkflowRuns) { r.artifactErr = unread },
	} {
		t.Run(name, func(t *testing.T) {
			runs := resumable(pollAt.Add(time.Hour))
			breakRead(runs)
			q := &fakeQueue{minutesStopped: []StageRun{minutesRun("FRG-1")}}
			d := pollDeps(fakeSource{issues: []Issue{{ID: "FRG-1", StateType: "started"}}}, q, &fakeWorkflow{})
			d.Runs = runs
			pollMinutes(t, d)
			if len(q.resumed) != 0 {
				t.Fatalf("resumed = %+v, want the run left stopped", q.resumed)
			}
		})
	}
}

func TestPollChecksAWaitingRunsSavedResultAgainAtItsDispatch(t *testing.T) {
	later := pollAt.Add(time.Hour)
	for name, tt := range map[string]struct {
		runs       *fakeWorkflowRuns
		rebuildErr error
		rebuilt    []string
		dispatched bool
	}{
		"still there":           {runs: resumable(later), dispatched: true},
		"expired while waiting": {runs: resumable(pollAt), rebuilt: []string{minutesRebuildUnavailable}, dispatched: true},
		"unreadable":            {runs: &fakeWorkflowRuns{infoErr: map[string]error{minutesRunURL: errors.New("bad gateway")}}},
		"not moved":             {runs: resumable(pollAt), rebuildErr: errors.New("unavailable")},
	} {
		t.Run(name, func(t *testing.T) {
			q := &fakeQueue{rebuildErr: tt.rebuildErr, candidates: []Candidate{
				{RunID: "FRG-1", Repo: "octo/private", Size: "S", Private: true, ResumeURL: minutesRunURL},
			}}
			w := &fakeWorkflow{}
			d := pollDeps(fakeSource{}, q, w)
			d.Runs = tt.runs
			pollMinutes(t, d)
			if !slices.Equal(q.rebuilt, tt.rebuilt) || (len(w.claims) == 1) != tt.dispatched || len(q.released) != 0 {
				t.Fatalf("rebuilt %v, dispatched %+v, released %v", q.rebuilt, w.claims, q.released)
			}
			if tt.dispatched {
				wantURL, wantAttempt := minutesRunURL, 0
				if tt.rebuilt != nil {
					wantURL, wantAttempt = "", 1
				}
				if w.claims[0].ResumeURL != wantURL || w.claims[0].Attempt != wantAttempt || len(q.settledEnded) != 0 {
					t.Fatalf("dispatched %+v, settled %+v, want attempt %d of %q", w.claims, q.settledEnded, wantAttempt, wantURL)
				}
				return
			}
			if len(q.settledEnded) != 1 || q.settledEnded[0].reason != runner.StopGitHubMinutes || q.settledEnded[0].run != minutesRun("FRG-1") {
				t.Fatalf("settled = %+v, want the run stopped as it was", q.settledEnded)
			}
		})
	}
}

func TestPollDispatchesNoTryAnotherPollTook(t *testing.T) {
	for name, tt := range map[string]struct {
		resumeURL string
		minutes   fakeMinutes
	}{
		"a fresh build":         {"", fakeMinutes{taken: true}},
		"a run to continue":     {minutesRunURL, fakeMinutes{taken: true}},
		"an unreserved try":     {"", fakeMinutes{reserveErr: errors.New("unavailable")}},
		"nobody else, so tried": {minutesRunURL, fakeMinutes{}},
	} {
		t.Run(name, func(t *testing.T) {
			tt.minutes.pauses = []GitHubMinutesPause{octoPause(pollAt.Add(-24 * time.Hour))}
			q := &fakeQueue{candidates: []Candidate{{RunID: "FRG-1", Repo: "octo/private", Size: "S", Private: true, ResumeURL: tt.resumeURL}}}
			w := &fakeWorkflow{}
			d := pollDeps(fakeSource{}, q, w)
			d.Runs, d.Minutes = resumable(pollAt.Add(time.Hour)), &tt.minutes
			pollMinutes(t, d)
			if !tt.minutes.taken && tt.minutes.reserveErr == nil {
				if len(w.claims) != 1 || !slices.Equal(tt.minutes.reserved, []string{"FRG-1 " + minutesRunURL}) {
					t.Fatalf("dispatched %+v, reserved %v, want one reserved try", w.claims, tt.minutes.reserved)
				}
				return
			}
			resumed := tt.resumeURL != ""
			if len(w.claims) != 0 || (len(q.settledEnded) == 1) != resumed || (len(q.released) == 1) == resumed {
				t.Fatalf("dispatched %+v, settled %+v, released %v, want the run put back", w.claims, q.settledEnded, q.released)
			}
		})
	}
}

func TestDispatchOfAFailedRerunBuildsAgainOnlyWhenGitHubRefusedIt(t *testing.T) {
	refused := &APIError{Status: 403}
	ended := RunInfo{Status: "completed", ModelSucceeded: true}
	for name, tt := range map[string]struct {
		info       RunInfo
		cause      error
		readErr    error
		rebuildErr error
		rebuilt    bool
		kept       bool
		settled    runner.StopReason
	}{
		"built again":          {info: ended, cause: refused, rebuilt: true},
		"pull request open":    {info: RunInfo{Status: "completed", PROpened: true}, cause: refused, settled: runner.StopWorkflowEnded},
		"run unreadable":       {readErr: errors.New("unavailable"), cause: refused, settled: runner.StopGitHubMinutes},
		"attempt not renewed":  {info: ended, cause: refused, rebuildErr: errors.New("unavailable"), settled: runner.StopGitHubMinutes},
		"accepted, queued":     {info: RunInfo{Status: "queued"}, cause: context.DeadlineExceeded, kept: true},
		"accepted, running":    {info: RunInfo{Status: "in_progress"}, cause: context.DeadlineExceeded, kept: true},
		"timed out, not shown": {info: ended, cause: context.DeadlineExceeded, settled: runner.StopGitHubMinutes},
		"GitHub failed":        {info: ended, cause: &APIError{Status: 502}, settled: runner.StopGitHubMinutes},
		"asked too often, 429": {info: ended, cause: &APIError{Status: 429}, settled: runner.StopGitHubMinutes},
		"asked too often, 403": {info: ended, cause: &APIError{Status: 403, Reason: "You have exceeded a secondary Rate Limit"}, settled: runner.StopGitHubMinutes},
	} {
		t.Run(name, func(t *testing.T) {
			q, w := &fakeQueue{rebuildErr: tt.rebuildErr}, &fakeWorkflow{errOnResume: tt.cause}
			runs := &fakeWorkflowRuns{infos: map[string]RunInfo{minutesRunURL: tt.info}}
			if tt.readErr != nil {
				runs.infoErr = map[string]error{minutesRunURL: tt.readErr}
			}
			d := pollDeps(fakeSource{}, q, w)
			d.Runs = runs
			url, err := dispatch(context.Background(), d, Claim{RunID: "FRG-1", Repo: "octo/private", ResumeURL: minutesRunURL})
			if tt.kept {
				if err != nil || url != minutesRunURL || len(w.claims) != 0 || len(q.rebuilt) != 0 || len(q.settledEnded) != 0 || len(q.stageURLs) != 1 {
					t.Fatalf("url %q, err %v, dispatched %+v, rebuilt %v, settled %+v, want the running run kept", url, err, w.claims, q.rebuilt, q.settledEnded)
				}
				return
			}
			if tt.rebuilt {
				if err != nil || len(w.claims) != 1 || w.claims[0].ResumeURL != "" || w.claims[0].Attempt != 1 ||
					!slices.Equal(q.rebuilt, []string{minutesRebuildRerunFailed}) || len(q.settledEnded) != 0 {
					t.Fatalf("err %v, dispatched %+v, rebuilt %v, settled %+v, want one fresh next attempt", err, w.claims, q.rebuilt, q.settledEnded)
				}
				return
			}
			if err == nil || len(w.claims) != 0 || len(q.released) != 0 || len(q.settledEnded) != 1 || q.settledEnded[0].reason != tt.settled ||
				q.settledEnded[0].run != minutesRun("FRG-1") {
				t.Fatalf("err %v, dispatched %+v, released %v, settled %+v, want only a %s stop", err, w.claims, q.released, q.settledEnded, tt.settled)
			}
		})
	}
}
