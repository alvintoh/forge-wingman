package dispatcher

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
)

type fakeArchived struct {
	tickets   []ArchivedTicket
	readErr   error
	failing   map[string]bool
	projects  []string
	cancelled []string
}

func (f *fakeArchived) OpenArchived(_ context.Context, projects []string) ([]ArchivedTicket, error) {
	f.projects = projects
	return f.tickets, f.readErr
}

func (f *fakeArchived) CancelArchived(_ context.Context, t ArchivedTicket) error {
	if f.failing[t.ID] {
		return errors.New("linear refused")
	}
	f.cancelled = append(f.cancelled, t.ID)
	return nil
}

func archivedPoll(t *testing.T, listed []PhaseProject, archived *fakeArchived) (*fakeProjectIssues, *fakeSnapshots, string) {
	t.Helper()
	var logs bytes.Buffer
	issues := &fakeProjectIssues{issues: []Issue{phaseIssue("FRG-4", "unstarted", "P1", 1, "")}}
	snaps := &fakeSnapshots{}
	d := phaseDeps(&fakePhaseProjects{listed: listed}, snaps, fakeRuns{}, issues)
	d.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	d.ProjectPhases.Archived = archived
	pollProjects(context.Background(), d, widgetReach, nil)
	return issues, snaps, logs.String()
}

func archived(id string) ArchivedTicket {
	return ArchivedTicket{IssueID: "uuid-" + id, ID: id, Project: "Roadmap", CanceledState: "state-canceled"}
}

func TestPollProjectsCancelsEachOpenArchivedTicket(t *testing.T) {
	a := &fakeArchived{tickets: []ArchivedTicket{archived("FRG-52"), archived("FRG-79")}}
	_, snaps, logs := archivedPoll(t, []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap"}}, a)
	if !slices.Equal(a.projects, []string{"Roadmap"}) {
		t.Errorf("read projects %v, want the listed project", a.projects)
	}
	if !slices.Equal(a.cancelled, []string{"FRG-52", "FRG-79"}) {
		t.Fatalf("cancelled %v, want both archived tickets", a.cancelled)
	}
	for _, id := range []string{"FRG-52", "FRG-79"} {
		if !strings.Contains(logs, "msg=archivedTicketCancelled ticket="+id+" project=Roadmap") {
			t.Errorf("no archivedTicketCancelled line for %s in:\n%s", id, logs)
		}
	}
	if len(snaps.got) != 1 {
		t.Errorf("snapshots = %+v, want the poll to carry on", snaps.got)
	}
}

func TestPollProjectsSweepsAPausedProjectAndDelegatesNothing(t *testing.T) {
	a := &fakeArchived{tickets: []ArchivedTicket{archived("FRG-52")}}
	issues, _, _ := archivedPoll(t, []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap", Paused: true}}, a)
	if !slices.Equal(a.cancelled, []string{"FRG-52"}) {
		t.Fatalf("cancelled %v, want the paused project swept", a.cancelled)
	}
	if len(issues.delegated) != 0 {
		t.Fatalf("delegated %v, want the sweep to delegate nothing", issues.delegated)
	}
}

func TestPollProjectsLogsAFailedArchivedReadAndCarriesOn(t *testing.T) {
	a := &fakeArchived{readErr: errors.New("linear down")}
	issues, snaps, logs := archivedPoll(t, []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap"}}, a)
	if !strings.Contains(logs, "msg=archivedTicketNotCancelled projects=Roadmap") || !strings.Contains(logs, "linear down") {
		t.Fatalf("no archivedTicketNotCancelled line with the error in:\n%s", logs)
	}
	if issues.reads != 1 || len(snaps.got) != 1 || snaps.got[0].Unreadable {
		t.Fatalf("reads %d, snapshots %+v, want the poll to carry on", issues.reads, snaps.got)
	}
}

func TestPollProjectsCancelsTheRestBesideOneThatFails(t *testing.T) {
	a := &fakeArchived{
		tickets: []ArchivedTicket{archived("FRG-52"), archived("FRG-79"), archived("FRG-80")},
		failing: map[string]bool{"FRG-79": true},
	}
	_, snaps, logs := archivedPoll(t, []PhaseProject{{Repository: "octo/widget", LinearProject: "Roadmap"}}, a)
	if !slices.Equal(a.cancelled, []string{"FRG-52", "FRG-80"}) {
		t.Fatalf("cancelled %v, want the two that did not fail", a.cancelled)
	}
	if !strings.Contains(logs, "msg=archivedTicketNotCancelled ticket=FRG-79 project=Roadmap") {
		t.Fatalf("no archivedTicketNotCancelled line for FRG-79 in:\n%s", logs)
	}
	if strings.Contains(logs, "msg=archivedTicketCancelled ticket=FRG-79") {
		t.Errorf("FRG-79 logged as cancelled after its update failed:\n%s", logs)
	}
	if len(snaps.got) != 1 {
		t.Errorf("snapshots = %+v, want the poll to carry on", snaps.got)
	}
}
