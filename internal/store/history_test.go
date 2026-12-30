package store

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

// historyBase is later than any row another test writes, so the history reads
// only this test's rows.
var historyBase = time.Date(2032, 1, 1, 0, 0, 0, 0, time.UTC)

func TestRecentSettledListsTheNewestSettledRunsWithHowEachEnded(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("history-%d", time.Now().UnixNano())
	settled := func(age time.Duration, extra map[string]any) map[string]any {
		r := map[string]any{
			"ticket_id": "ABC-1", "outcome": string(runner.OutcomePROpened), "settled_at": historyBase.Add(-age),
		}
		for k, v := range extra {
			r[k] = v
		}
		return r
	}
	rows := map[string]map[string]any{
		"merged by owner": settled(time.Hour, map[string]any{"merged_by_owner_at": historyBase, "repo": "octo/scratch"}),
		"merged by a poll": settled(2*time.Hour, map[string]any{
			"rewrite_merged_at": historyBase, "merged_by_owner_at": time.Time{},
		}),
		"open draft": settled(3*time.Hour, map[string]any{
			"wait_reason": "draft", "merged_by_owner_at": time.Time{},
		}),
		"stopped": settled(4*time.Hour, map[string]any{
			"outcome": string(runner.OutcomeBudgetStop), "stop_reason": string(runner.StopAllowanceExhausted),
			"repo": "octo/other",
		}),
		"never settled":      {"ticket_id": "ABC-2", "outcome": string(runner.OutcomeStopped), "settled_at": time.Time{}},
		"oldest":             settled(5*time.Hour, map[string]any{"cancelled_by_owner_at": historyBase, "removed_at": historyBase}),
		"older than the cap": settled(6*time.Hour, nil),
	}
	var ids []string
	for name, data := range rows {
		id := prefix + "-" + name
		ids = append(ids, id)
		if _, err := client.Collection(runsCollection).Doc(id).Set(ctx, data); err != nil {
			t.Fatal(err)
		}
	}
	forget(t, client, ids...)

	got, err := NewRecords(client).RecentSettled(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, r := range got {
		names = append(names, r.Run[len(prefix)+1:])
	}
	if want := []string{"merged by owner", "merged by a poll", "open draft", "stopped", "oldest"}; !slices.Equal(names, want) {
		t.Fatalf("history = %v, want %v", names, want)
	}
	wantMerged := []bool{true, true, false, false, false}
	for i, r := range got {
		if r.Merged != wantMerged[i] {
			t.Errorf("%s merged = %t, want %t", names[i], r.Merged, wantMerged[i])
		}
	}
	if !got[4].Cancelled || got[2].Cancelled {
		t.Errorf("cancelled = %t and %t, want the owner's cancel read on the oldest and nowhere else", got[4].Cancelled, got[2].Cancelled)
	}
	if !got[4].Removed || got[2].Removed {
		t.Errorf("removed = %t and %t, want the removal read on the oldest and nowhere else", got[4].Removed, got[2].Removed)
	}
	if got[2].WaitReason != runner.WaitDraft || got[2].Ticket != "ABC-1" || got[2].Outcome != runner.OutcomePROpened {
		t.Errorf("open draft = %+v, want its ticket, outcome and wait reason", got[2])
	}
	if got[3].Outcome != runner.OutcomeBudgetStop || got[3].StopReason != runner.StopAllowanceExhausted {
		t.Errorf("stopped = %+v, want its outcome and stop reason", got[3])
	}
	if !got[0].SettledAt.Equal(historyBase.Add(-time.Hour)) {
		t.Errorf("newest settled at %v, want %v", got[0].SettledAt, historyBase.Add(-time.Hour))
	}
	if got[0].Repo != "octo/scratch" || got[3].Repo != "octo/other" || got[2].Repo != "" {
		t.Errorf("repositories = %q, %q and %q, want the recorded ones and none for the row that records none", got[0].Repo, got[3].Repo, got[2].Repo)
	}
}

// TestRecentSettledReadsEitherMergeAloneAsMerged asserts a row carrying only the
// owner's merge time, or only a merge a poll measured, lists as merged whatever
// its checks result, on a project of its own so the newest rows are these.
func TestRecentSettledReadsEitherMergeAloneAsMerged(t *testing.T) {
	queue(t) // skips without the emulator
	ctx := context.Background()
	client, err := firestore.NewClient(ctx, fresh("forge-wingman-history"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	seedRow(t, client, "merged by owner", map[string]any{
		"settled_at": historyBase, "outcome": string(runner.OutcomePROpened),
		"merged_by_owner_at": historyBase, "checks_result": dispatcher.CheckFailing,
	})
	seedRow(t, client, "merged by a poll", map[string]any{
		"settled_at": historyBase.Add(-time.Hour), "outcome": string(runner.OutcomePROpened),
		"rewrite_merged_at": historyBase, "checks_result": dispatcher.CheckUnresolved,
	})

	got, err := NewRecords(client).RecentSettled(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Run != "merged by owner" || !got[0].Merged || got[1].Run != "merged by a poll" || !got[1].Merged {
		t.Fatalf("history = %+v, want both runs merged, newest first", got)
	}
}

func TestHistoryRunReadsTheRepositoryTheRowRecords(t *testing.T) {
	tests := []struct {
		name string
		row  map[string]any
		want string
	}{
		{"a recorded repository", map[string]any{"repo": "octo/scratch"}, "octo/scratch"},
		{"no repository field", map[string]any{}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.row["ticket_id"] = "ABC-1"
			got := historyRun("r", tt.row)
			if got.Repo != tt.want || got.Ticket != "ABC-1" {
				t.Errorf("historyRun = repo %q, ticket %q, want repo %q and ticket ABC-1", got.Repo, got.Ticket, tt.want)
			}
		})
	}
}

func TestSettledMergedIsTrueOnlyForAMergeThatHappened(t *testing.T) {
	at := time.Date(2032, 1, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		row  map[string]any
		want bool
	}{
		{"no merge field", map[string]any{}, false},
		{"owner merge time is the zero time", map[string]any{"merged_by_owner_at": time.Time{}}, false},
		{"merged by owner", map[string]any{"merged_by_owner_at": at}, true},
		{"merged measured by a poll", map[string]any{"rewrite_merged_at": at}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := settledMerged(tt.row); got != tt.want {
				t.Errorf("settledMerged = %t, want %t", got, tt.want)
			}
		})
	}
}

// TestRecentSettledForListsOneRepositorysRunsAmongTheScanned asserts a scoped read
// matches the repository without regard to case, stops at the limit, pages on
// from the last run read, and never reaches a run past the scan bound. It runs
// on a project of its own so the newest rows are these.
func TestRecentSettledForListsOneRepositorysRunsAmongTheScanned(t *testing.T) {
	queue(t) // skips without the emulator
	ctx := context.Background()
	client, err := firestore.NewClient(ctx, fresh("forge-wingman-history-scoped"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	for i, row := range []struct{ id, repo string }{
		{"a", "Octo/Scratch"}, {"b", "octo/other"}, {"c", "octo/scratch"}, {"d", "octo/other"}, {"e", "octo/scratch"},
	} {
		seedRow(t, client, row.id, map[string]any{
			"settled_at": historyBase.Add(-time.Duration(i) * time.Hour), "outcome": string(runner.OutcomePROpened), "repo": row.repo,
		})
	}
	recs := NewRecords(client)

	tests := []struct {
		name              string
		repo              string
		limit, scan, page int
		want              []string
	}{
		{"any case, within the scan", "OCTO/scratch", 10, 4, 100, []string{"a", "c"}},
		{"stops at the limit", "octo/scratch", 1, 4, 100, []string{"a"}},
		{"a wider scan reaches older runs", "octo/scratch", 10, 5, 100, []string{"a", "c", "e"}},
		{"pages carry on from the last run read", "octo/scratch", 10, 5, 2, []string{"a", "c", "e"}},
		{"the scan bound holds across pages", "octo/scratch", 10, 4, 3, []string{"a", "c"}},
		{"a page past the last run ends the read", "octo/scratch", 10, 50, 2, []string{"a", "c", "e"}},
		{"an unknown repository", "octo/missing", 10, 5, 2, []string{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := recs.recentSettledFor(ctx, tt.repo, tt.limit, tt.scan, tt.page)
			if err != nil {
				t.Fatal(err)
			}
			if got == nil {
				t.Fatal("history = nil, want a list")
			}
			if ids := runIDs(got); !slices.Equal(ids, tt.want) {
				t.Errorf("history = %v, want %v", ids, tt.want)
			}
		})
	}

	got, err := recs.RecentSettledFor(ctx, "octo/scratch", 2)
	if err != nil {
		t.Fatal(err)
	}
	if ids := runIDs(got); !slices.Equal(ids, []string{"a", "c"}) {
		t.Errorf("RecentSettledFor = %v, want a and c: the scan is the bound, not the limit", ids)
	}
}

// runIDs is the run ids of runs, in order.
func runIDs(runs []SettledRun) []string {
	ids := []string{}
	for _, r := range runs {
		ids = append(ids, r.Run)
	}
	return ids
}
