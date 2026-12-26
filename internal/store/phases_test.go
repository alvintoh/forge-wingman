package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

var phaseAt = time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)

func TestPhasesSetKeepsTheProjectsOtherFields(t *testing.T) {
	p, client := projects(t)
	ctx := context.Background()
	repo := "Octo/" + fresh("Widget")
	cleanupProjects(t, client, repo)
	added := phaseAt.Add(-time.Hour)
	if err := p.Add(ctx, "Roadmap", repo, added); err != nil {
		t.Fatal(err)
	}
	if err := NewPhases(client).Set(ctx, repo, true, phaseAt); err != nil {
		t.Fatal(err)
	}
	snap, err := client.Collection(projectsCollection).Doc(projectDocID(repo)).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var stored projectDoc
	if err := snap.DataTo(&stored); err != nil {
		t.Fatal(err)
	}
	if stored.LinearProject != "Roadmap" || stored.Repository != repo || !stored.AddedAt.Equal(added) {
		t.Fatalf("stored %+v, want the project's own fields as added", stored)
	}
	data := snap.Data()
	if paused, _ := data[pausedField].(bool); !paused {
		t.Fatalf("paused = %v, want true", data[pausedField])
	}
	if at, _ := data[pausedAtField].(time.Time); !at.Equal(phaseAt) {
		t.Fatalf("paused_at = %v, want %v", data[pausedAtField], phaseAt)
	}
}

func TestPhasesSetRefusesARepositoryNoProjectLists(t *testing.T) {
	_, client := projects(t)
	ctx := context.Background()
	repo := "Octo/" + fresh("Unlisted")
	cleanupProjects(t, client, repo)
	err := NewPhases(client).Set(ctx, repo, true, phaseAt)
	if !errors.Is(err, ErrRepositoryNotListed) {
		t.Fatalf("err = %v, want ErrRepositoryNotListed", err)
	}
	_, err = client.Collection(projectsCollection).Doc(projectDocID(repo)).Get(ctx)
	if status.Code(err) != codes.NotFound {
		t.Fatalf("Get after the refused set = %v, want the document absent", err)
	}
}

func TestPhasesPausedListsOnlyTheProjectsTheOwnerPaused(t *testing.T) {
	p, client := projects(t)
	ctx := context.Background()
	phases := NewPhases(client)
	stopped, running, resumed := "Octo/"+fresh("Stopped"), "Octo/"+fresh("Running"), "Octo/"+fresh("Resumed")
	cleanupProjects(t, client, stopped, running, resumed)
	for _, repo := range []string{stopped, running, resumed} {
		if err := p.Add(ctx, "Roadmap", repo, phaseAt); err != nil {
			t.Fatal(err)
		}
	}
	for repo, paused := range map[string]bool{stopped: true, resumed: false} {
		if err := phases.Set(ctx, repo, paused, phaseAt); err != nil {
			t.Fatal(err)
		}
	}
	got, err := phases.Paused(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !got[strings.ToLower(stopped)] || got[strings.ToLower(running)] || got[strings.ToLower(resumed)] {
		t.Fatalf("paused = %v, want only %s", got, strings.ToLower(stopped))
	}
}

// listedProject is repo's project as Listed reads it.
func listedProject(t *testing.T, phases *Phases, repo string) dispatcher.PhaseProject {
	t.Helper()
	listed, err := phases.Listed(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(listed, func(p dispatcher.PhaseProject) bool { return p.Repository == repo })
	if i < 0 {
		t.Fatalf("%s is not listed", repo)
	}
	return listed[i]
}

func TestClearBlockersIsSavedAloneAndGoesWithTheProject(t *testing.T) {
	p, client := projects(t)
	ctx := context.Background()
	phases := NewPhases(client)
	repo, other := "Octo/"+fresh("Widget"), "Octo/"+fresh("Gadget")
	cleanupProjects(t, client, repo, other)
	for _, r := range []string{repo, other} {
		if err := p.Add(ctx, "Roadmap", r, phaseAt); err != nil {
			t.Fatal(err)
		}
	}
	if err := phases.Set(ctx, repo, true, phaseAt); err != nil {
		t.Fatal(err)
	}
	if err := phases.RequestStart(ctx, repo, "P1", phaseAt); err != nil {
		t.Fatal(err)
	}
	before := listedProject(t, phases, repo)
	if !before.ClearBlockers {
		t.Fatal("clear blockers reads false with none saved, want true")
	}
	if err := phases.SetClearBlockers(ctx, strings.ToLower(repo), false); err != nil {
		t.Fatal(err)
	}
	want := before
	want.ClearBlockers = false
	if got := listedProject(t, phases, repo); got != want {
		t.Fatalf("after the save %+v, want only clear blockers changed: %+v", got, want)
	}
	if !listedProject(t, phases, other).ClearBlockers {
		t.Error("the save changed another project's setting")
	}
	if err := phases.SetClearBlockers(ctx, repo, true); err != nil {
		t.Fatal(err)
	}
	if got := listedProject(t, phases, repo); got != before {
		t.Fatalf("saved back on %+v, want %+v", got, before)
	}

	if err := phases.SetClearBlockers(ctx, repo, false); err != nil {
		t.Fatal(err)
	}
	for name, write := range map[string]func() error{
		"a stop":             func() error { return phases.Set(ctx, repo, true, phaseAt) },
		"a resume":           func() error { return phases.Set(ctx, repo, false, phaseAt) },
		"a start request":    func() error { return phases.RequestStart(ctx, repo, "P1", phaseAt) },
		"a resolved request": func() error { return phases.ResolveStart(ctx, repo, phaseAt, "") },
	} {
		if err := write(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if listedProject(t, phases, repo).ClearBlockers {
			t.Fatalf("%s lost the saved clear blockers", name)
		}
	}
	if _, err := p.Remove(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if err := p.Add(ctx, "Roadmap", repo, phaseAt); err != nil {
		t.Fatal(err)
	}
	if !listedProject(t, phases, repo).ClearBlockers {
		t.Error("a project removed and added again kept clear blockers off")
	}
}

func TestSetClearBlockersRefusesARepositoryNoProjectLists(t *testing.T) {
	_, client := projects(t)
	ctx := context.Background()
	repo := "Octo/" + fresh("Unlisted")
	cleanupProjects(t, client, repo)
	if err := NewPhases(client).SetClearBlockers(ctx, repo, false); !errors.Is(err, ErrRepositoryNotListed) {
		t.Fatalf("err = %v, want ErrRepositoryNotListed", err)
	}
	if _, err := client.Collection(projectsCollection).Doc(projectDocID(repo)).Get(ctx); status.Code(err) != codes.NotFound {
		t.Fatalf("Get after the refused save = %v, want the document absent", err)
	}
}

func TestAClearBlockersThatIsNotABooleanReadsFalseAndFailsNoRead(t *testing.T) {
	p, client := projects(t)
	ctx := context.Background()
	phases := NewPhases(client)
	for name, stored := range map[string]any{"a string": "true", "null": nil} {
		t.Run(name, func(t *testing.T) {
			repo := "Octo/" + fresh("Widget")
			cleanupProjects(t, client, repo)
			if err := p.Add(ctx, "Roadmap", repo, phaseAt); err != nil {
				t.Fatal(err)
			}
			if err := phases.Set(ctx, repo, true, phaseAt); err != nil {
				t.Fatal(err)
			}
			if _, err := client.Collection(projectsCollection).Doc(projectDocID(repo)).Update(ctx,
				[]firestore.Update{{Path: "clear_blockers", Value: stored}}); err != nil {
				t.Fatal(err)
			}
			if listedProject(t, phases, repo).ClearBlockers {
				t.Error("clear blockers reads true")
			}
			if paused, err := phases.Paused(ctx); err != nil || !paused[strings.ToLower(repo)] {
				t.Errorf("Paused = %v, %v, want the project still paused", paused, err)
			}
		})
	}
}
