package dispatcher

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

const minutesRunURL = "https://github.com/octo/private/actions/runs/42"

func minutesConfig(repos ...string) Config {
	c := buildConfig
	c.Repos = repos
	return c
}

func TestGitHubMinutesResetIsTheFirstOfNextMonthUTCAndProbesRunDaily(t *testing.T) {
	at := time.Date(2026, 12, 31, 23, 30, 0, 0, time.UTC)
	reset := GitHubMinutesReset(at)
	if want := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC); !reset.Equal(want) {
		t.Fatalf("reset = %v, want %v", reset, want)
	}
	p := GitHubMinutesPause{Account: "octo", Until: time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC), LastProbeAt: at}
	if p.MayProbe(at.Add(time.Hour)) {
		t.Fatal("MayProbe allowed a second probe on the same UTC day")
	}
	if !p.MayProbe(time.Date(2027, 1, 1, 0, 1, 0, 0, time.UTC)) {
		t.Fatal("MayProbe withheld the next UTC day's probe")
	}
	if p.MayProbe(p.Until) {
		t.Fatal("MayProbe allowed a probe after the pause ended")
	}
}

func TestPollSettlesAnEndedRunRefusedForMinutesAndPausesItsAccount(t *testing.T) {
	q := &fakeQueue{
		claimedRuns:    []ClaimedRun{{RunID: "FRG-1", Ticket: "FRG-1", Repo: "octo/private", Attempt: 2, WorkflowRunURL: minutesRunURL}},
		settledTickets: map[string]WorkflowSettled{
			"FRG-1": {RunID: "FRG-1", Ticket: "FRG-1", Attempt: 2, TicketState: "state-1"},
		},
	}
	runs := &fakeWorkflowRuns{infos: map[string]RunInfo{
		minutesRunURL: {Status: "completed", Conclusion: "failure", Started: true, MinutesRefused: true, ModelSucceeded: true},
	}}
	minutes := &fakeMinutes{}
	notices := &fakeNotices{}
	tickets := &fakeTicketStates{}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.Runs, d.Minutes, d.Notices, d.TicketStates = runs, minutes, notices, tickets
	if _, err := Poll(context.Background(), d, minutesConfig("octo/private")); err != nil {
		t.Fatal(err)
	}
	if len(q.settledEnded) != 1 {
		t.Fatalf("settled %+v, want one", q.settledEnded)
	}
	got := q.settledEnded[0]
	if got.reason != runner.StopGitHubMinutes || got.attempt != 2 || got.workflowRunURL != minutesRunURL || got.stage != "" {
		t.Fatalf("settled call = %+v", got)
	}
	if !strings.Contains(got.detail, "GitHub Actions minutes are used up") {
		t.Fatalf("detail = %q, want it to say minutes were used up", got.detail)
	}
	if len(tickets.restored) != 1 || tickets.restored[0].ticket != "FRG-1" || tickets.restored[0].state != "state-1" {
		t.Fatalf("restored = %+v, want the claimed ticket put back", tickets.restored)
	}
	if len(minutes.started) != 1 {
		t.Fatalf("pauses started = %+v, want one", minutes.started)
	}
	started := minutes.started[0]
	if started.Account != "octo" || !started.Until.Equal(GitHubMinutesReset(pollAt)) || !started.LastProbeAt.Equal(pollAt) {
		t.Fatalf("pause = %+v, want octo until %v with no probe before the next UTC day", started, GitHubMinutesReset(pollAt))
	}
	if len(notices.raised) != 1 || notices.raised[0].ID != githubMinutesNoticeID("octo", GitHubMinutesReset(pollAt)) {
		t.Fatalf("notices = %+v, want one pause notice", notices.raised)
	}
	if !strings.Contains(notices.raised[0].Detail, "GitHub Actions minutes are used up") ||
		!strings.Contains(notices.raised[0].Detail, "2026-10-01") {
		t.Fatalf("notice = %+v, want why and expected end", notices.raised[0])
	}
}

func TestPollSettlesANonMinutesWorkflowEndingWithItsOwnReason(t *testing.T) {
	const url = "https://github.com/octo/private/actions/runs/43"
	q := &fakeQueue{claimedRuns: []ClaimedRun{{RunID: "FRG-1", Ticket: "FRG-1", Repo: "octo/private", WorkflowRunURL: url}}}
	runs := &fakeWorkflowRuns{infos: map[string]RunInfo{url: {Status: "completed", Conclusion: "cancelled"}}}
	minutes := &fakeMinutes{}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.Runs, d.Minutes = runs, minutes
	if _, err := Poll(context.Background(), d, minutesConfig("octo/private")); err != nil {
		t.Fatal(err)
	}
	if len(q.settledEnded) != 1 || q.settledEnded[0].reason != runner.StopWorkflowEnded {
		t.Fatalf("settled = %+v, want workflow-ended", q.settledEnded)
	}
	if len(minutes.started) != 0 {
		t.Fatalf("pauses = %+v, want none for a non-minutes ending", minutes.started)
	}
}

func TestPollLeavesRunsGitHubSaysAreUnfinishedOrCannotBeAskedAbout(t *testing.T) {
	const (
		queuedURL     = "https://github.com/octo/private/actions/runs/44"
		inProgressURL = "https://github.com/octo/private/actions/runs/45"
		errorURL      = "https://github.com/octo/private/actions/runs/46"
	)
	q := &fakeQueue{claimedRuns: []ClaimedRun{
		{RunID: "FRG-q", Repo: "octo/private", WorkflowRunURL: queuedURL},
		{RunID: "FRG-i", Repo: "octo/private", WorkflowRunURL: inProgressURL},
		{RunID: "FRG-e", Repo: "octo/private", WorkflowRunURL: errorURL},
		{RunID: "FRG-no-url", Repo: "octo/private"},
	}}
	runs := &fakeWorkflowRuns{
		infos: map[string]RunInfo{
			queuedURL:     {Status: "queued"},
			inProgressURL: {Status: "in_progress", Started: true},
		},
		infoErr: map[string]error{errorURL: errors.New("forbidden")},
	}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.Runs = runs
	if _, err := Poll(context.Background(), d, minutesConfig("octo/private")); err != nil {
		t.Fatal(err)
	}
	if len(q.settledEnded) != 0 {
		t.Fatalf("settled = %+v, want every unfinished or unreadable run left alone", q.settledEnded)
	}
	if slices.Contains(runs.inspected, "") {
		t.Fatalf("inspected = %v, want the run with no address never asked about", runs.inspected)
	}
}

func TestPollHoldsPrivateRepositoriesWhileMinutesPausedAndLetsPublicCarryOn(t *testing.T) {
	until := GitHubMinutesReset(pollAt)
	minutes := &fakeMinutes{pauses: []GitHubMinutesPause{{
		Account: "octo", PausedAt: pollAt.Add(-time.Hour), Until: until, LastProbeAt: pollAt, Reason: minutesReasonText,
	}}}
	q := &fakeQueue{candidates: []Candidate{
		{RunID: "FRG-1", Repo: "octo/private", Size: "S", Private: true, Priority: 1},
		{RunID: "FRG-2", Repo: "octo/public", Size: "S", Private: false, Priority: 2},
		{RunID: "FRG-3", Repo: "other/private", Size: "S", Private: true, Priority: 3},
	}}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.Minutes = minutes
	if _, err := Poll(context.Background(), d, minutesConfig("octo/private", "octo/public", "other/private")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(q.claimed, []string{"FRG-2", "FRG-3"}) {
		t.Fatalf("claimed = %v, want the public run and the other account's private run", q.claimed)
	}
	for _, call := range q.tryClaims {
		if call.runID == "FRG-1" {
			t.Fatalf("tried to claim the paused private run")
		}
	}
}

func TestPollAllowsOnePrivateProbePerUTCDayAndRecordsIt(t *testing.T) {
	until := GitHubMinutesReset(pollAt)
	minutes := &fakeMinutes{pauses: []GitHubMinutesPause{{
		Account: "octo", PausedAt: pollAt.Add(-48 * time.Hour), Until: until,
		LastProbeAt: pollAt.Add(-24 * time.Hour), Reason: minutesReasonText,
	}}}
	candidates := []Candidate{
		{RunID: "FRG-1", Repo: "octo/private", Size: "S", Private: true, Priority: 1},
		{RunID: "FRG-2", Repo: "octo/private", Size: "S", Private: true, Priority: 2},
		{RunID: "FRG-3", Repo: "octo/public", Size: "S", Private: false, Priority: 3},
	}
	q := &fakeQueue{candidates: candidates}
	w := &fakeWorkflow{url: "https://github.com/octo/private/actions/runs/7"}
	d := pollDeps(fakeSource{}, q, w)
	d.Minutes = minutes
	if _, err := Poll(context.Background(), d, minutesConfig("octo/private", "octo/public")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(q.claimed, []string{"FRG-1", "FRG-3"}) {
		t.Fatalf("claimed = %v, want one private probe and the public run", q.claimed)
	}
	if len(w.claims) != 2 || w.claims[0].ProbeAccount != "octo" || w.claims[1].ProbeAccount != "" {
		t.Fatalf("claims = %+v, want the private claim marked as the probe", w.claims)
	}
	if len(minutes.probes) != 1 || minutes.probes[0].account != "octo" || minutes.probes[0].runID != "FRG-1" {
		t.Fatalf("probes = %+v, want FRG-1 recorded", minutes.probes)
	}

	q2 := &fakeQueue{candidates: candidates}
	d2 := pollDeps(fakeSource{}, q2, &fakeWorkflow{})
	d2.Minutes = minutes
	if _, err := Poll(context.Background(), d2, minutesConfig("octo/private", "octo/public")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(q2.claimed, []string{"FRG-3"}) {
		t.Fatalf("second poll claimed = %v, want no second private probe the same UTC day", q2.claimed)
	}
}

func TestPollClearsAPauseWhenItsProbeStartsAndResumesSavedResults(t *testing.T) {
	const (
		oldURL   = "https://github.com/octo/private/actions/runs/50"
		probeURL = "https://github.com/octo/private/actions/runs/51"
	)
	until := GitHubMinutesReset(pollAt)
	minutes := &fakeMinutes{pauses: []GitHubMinutesPause{{
		Account: "octo", PausedAt: pollAt.Add(-24 * time.Hour), Until: until,
		LastProbeAt: pollAt.Add(-time.Hour), ProbeRepo: "octo/private", ProbeRunID: "FRG-p", ProbeRunURL: probeURL,
	}}}
	runs := &fakeWorkflowRuns{
		infos: map[string]RunInfo{
			probeURL: {Status: "in_progress", Started: true},
			oldURL:   {Status: "completed", ModelSucceeded: true},
		},
		artifacts: map[string][]RunArtifact{
			oldURL: {{Name: "ticket"}, {Name: "runner"}, {Name: "bundle"}},
		},
	}
	q := &fakeQueue{minutesStopped: []MinutesStoppedRun{{
		RunID: "FRG-2", Ticket: "FRG-2", Repo: "octo/private", Attempt: 1, WorkflowRunURL: oldURL,
	}}}
	notices := &fakeNotices{}
	d := pollDeps(fakeSource{issues: []Issue{{ID: "FRG-2", StateType: "started"}}}, q, &fakeWorkflow{})
	d.Runs, d.Minutes, d.Notices = runs, minutes, notices
	if _, err := Poll(context.Background(), d, minutesConfig("octo/private")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(minutes.cleared, []string{"octo"}) {
		t.Fatalf("cleared = %v, want the pause cleared", minutes.cleared)
	}
	if len(q.resumed) != 1 || q.resumed[0].rerunURL != oldURL || q.resumed[0].note != "" {
		t.Fatalf("resumed = %+v, want the saved result continued", q.resumed)
	}
	if !slices.Contains(notices.cleared, githubMinutesNoticeID("octo", until)) {
		t.Fatalf("cleared notices = %v, want the pause notice cleared", notices.cleared)
	}
}

func TestPollResumesExpiredPauseAndRebuildsWhenTheSavedResultIsGone(t *testing.T) {
	const oldURL = "https://github.com/octo/private/actions/runs/60"
	minutes := &fakeMinutes{pauses: []GitHubMinutesPause{{
		Account: "octo", PausedAt: pollAt.Add(-40 * 24 * time.Hour), Until: pollAt.Add(-time.Hour), Reason: minutesReasonText,
	}}}
	runs := &fakeWorkflowRuns{
		infos:     map[string]RunInfo{oldURL: {Status: "completed", ModelSucceeded: true}},
		artifacts: map[string][]RunArtifact{oldURL: {{Name: "bundle", Expired: true}}},
	}
	q := &fakeQueue{minutesStopped: []MinutesStoppedRun{{
		RunID: "FRG-2", Ticket: "FRG-2", Repo: "octo/private", Attempt: 1, WorkflowRunURL: oldURL,
	}}}
	d := pollDeps(fakeSource{issues: []Issue{{ID: "FRG-2", StateType: "started"}}}, q, &fakeWorkflow{})
	d.Runs, d.Minutes = runs, minutes
	if _, err := Poll(context.Background(), d, minutesConfig("octo/private")); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(minutes.cleared, []string{"octo"}) {
		t.Fatalf("cleared = %v, want the expired pause cleared", minutes.cleared)
	}
	if len(q.resumed) != 1 || q.resumed[0].rerunURL != "" || q.resumed[0].note != minutesRebuildUnavailable {
		t.Fatalf("resumed = %+v, want a fresh build saying why", q.resumed)
	}
}

func TestPollNeverRestartsAHeldTicketWhenAPauseEnds(t *testing.T) {
	const oldURL = "https://github.com/octo/private/actions/runs/70"
	minutes := &fakeMinutes{pauses: []GitHubMinutesPause{{
		Account: "octo", PausedAt: pollAt.Add(-time.Hour), Until: pollAt.Add(-time.Minute),
	}}}
	q := &fakeQueue{minutesStopped: []MinutesStoppedRun{{
		RunID: "FRG-2", Ticket: "FRG-2", Repo: "octo/private", Attempt: 1, WorkflowRunURL: oldURL,
	}}}
	d := pollDeps(fakeSource{issues: []Issue{{ID: "FRG-2", StateType: "started", Labels: []string{holdTicketLabel}}}}, q, &fakeWorkflow{})
	d.Runs, d.Minutes = &fakeWorkflowRuns{}, minutes
	if _, err := Poll(context.Background(), d, minutesConfig("octo/private")); err != nil {
		t.Fatal(err)
	}
	if len(q.resumed) != 0 {
		t.Fatalf("resumed = %+v, want a wingman:hold ticket never restarted", q.resumed)
	}
}

func TestPollRaisesOnePauseNoticeForSeveralRefusedRuns(t *testing.T) {
	const secondURL = "https://github.com/octo/private/actions/runs/81"
	q := &fakeQueue{claimedRuns: []ClaimedRun{
		{RunID: "FRG-1", Ticket: "FRG-1", Repo: "octo/private", WorkflowRunURL: minutesRunURL},
		{RunID: "FRG-2", Ticket: "FRG-2", Repo: "octo/private", WorkflowRunURL: secondURL},
	}}
	runs := &fakeWorkflowRuns{infos: map[string]RunInfo{
		minutesRunURL: {Status: "completed", MinutesRefused: true},
		secondURL:     {Status: "completed", MinutesRefused: true},
	}}
	minutes := &fakeMinutes{}
	notices := &fakeNotices{}
	d := pollDeps(fakeSource{}, q, &fakeWorkflow{})
	d.Runs, d.Minutes, d.Notices = runs, minutes, notices
	if _, err := Poll(context.Background(), d, minutesConfig("octo/private")); err != nil {
		t.Fatal(err)
	}
	if len(q.settledEnded) != 2 {
		t.Fatalf("settled = %+v, want both", q.settledEnded)
	}
	if len(minutes.started) != 1 {
		t.Fatalf("pauses = %+v, want one account pause", minutes.started)
	}
	if len(notices.raised) != 1 {
		t.Fatalf("notices = %+v, want one message for the pause, not one per ticket", notices.raised)
	}
}

func TestPollCarriesTheResumeURLIntoTheClaimAndFallsBackWhenRerunFails(t *testing.T) {
	const oldURL = "https://github.com/octo/private/actions/runs/90"
	q := &fakeQueue{candidates: []Candidate{{
		RunID: "FRG-1", Repo: "octo/private", Size: "S", Priority: 1, ResumeURL: oldURL,
	}}}
	w := &fakeWorkflow{errOnResume: true, url: "https://github.com/octo/private/actions/runs/91"}
	d := pollDeps(fakeSource{}, q, w)
	if _, err := Poll(context.Background(), d, minutesConfig("octo/private")); err != nil {
		t.Fatal(err)
	}
	if len(w.claims) != 1 || w.claims[0].ResumeURL != "" || w.claims[0].Attempt != 1 {
		t.Fatalf("claims = %+v, want the fresh fallback claim on the next attempt", w.claims)
	}
	if q.resumeNotes["FRG-1"] != minutesRebuildRerunFailed {
		t.Fatalf("resume notes = %v, want the rebuild reason recorded", q.resumeNotes)
	}

	q2 := &fakeQueue{candidates: []Candidate{{
		RunID: "FRG-1", Repo: "octo/private", Size: "S", Priority: 1, ResumeURL: oldURL,
	}}}
	w2 := &fakeWorkflow{url: oldURL}
	d2 := pollDeps(fakeSource{}, q2, w2)
	if _, err := Poll(context.Background(), d2, minutesConfig("octo/private")); err != nil {
		t.Fatal(err)
	}
	if len(w2.claims) != 1 || w2.claims[0].ResumeURL != oldURL {
		t.Fatalf("claims = %+v, want the claim to continue the saved result", w2.claims)
	}
}

func TestSavedResultAvailableNeedsTheModelResultAndItsArtifacts(t *testing.T) {
	const url = "https://github.com/octo/private/actions/runs/95"
	for name, tt := range map[string]struct {
		info      RunInfo
		artifacts []RunArtifact
		stage     string
		want      bool
	}{
		"bundle kept":          {RunInfo{Status: "completed", ModelSucceeded: true}, []RunArtifact{{Name: "ticket"}, {Name: "bundle"}}, "", true},
		"plan kept":            {RunInfo{Status: "completed", ModelSucceeded: true}, []RunArtifact{{Name: "ticket"}, {Name: "plan"}}, StagePlan, true},
		"plan missing":         {RunInfo{Status: "completed", ModelSucceeded: true}, []RunArtifact{{Name: "ticket"}}, StagePlan, false},
		"no change":            {RunInfo{Status: "completed", ModelSucceeded: true, CheckSkipped: true}, []RunArtifact{{Name: "ticket"}}, "", true},
		"model did not finish": {RunInfo{Status: "completed"}, []RunArtifact{{Name: "bundle"}}, "", false},
		"artifact expired":     {RunInfo{Status: "completed", ModelSucceeded: true}, []RunArtifact{{Name: "bundle", Expired: true}}, "", false},
		"no artifacts":         {RunInfo{Status: "completed", ModelSucceeded: true}, nil, "", false},
	} {
		t.Run(name, func(t *testing.T) {
			runs := &fakeWorkflowRuns{
				infos:     map[string]RunInfo{url: tt.info},
				artifacts: map[string][]RunArtifact{url: tt.artifacts},
			}
			got, err := savedResultAvailable(context.Background(), runs, "octo/private", url, tt.stage, pollAt)
			if err != nil || got != tt.want {
				t.Fatalf("savedResultAvailable = %v, %v, want %v", got, err, tt.want)
			}
		})
	}
}
