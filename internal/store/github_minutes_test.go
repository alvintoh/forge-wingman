package store

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

func TestGitHubMinutesStoresAndReadsBackAnActivePause(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	store := NewGitHubMinutes(client)
	account := strings.ToLower(fresh("Acct"))
	cleanup := func() { _ = store.doc(account).Delete(context.Background()) }
	t.Cleanup(cleanup)
	until := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	at := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	created, err := store.StartPause(ctx, dispatcher.GitHubMinutesPause{
		Account: strings.ToUpper(account), PausedAt: at, Until: until, Reason: "GitHub Actions minutes are used up",
	}, at)
	if err != nil || !created {
		t.Fatalf("StartPause = %v, %v, want created", created, err)
	}
	pauses, err := store.Pauses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(pauses, func(p dispatcher.GitHubMinutesPause) bool { return p.Account == account })
	if i < 0 {
		t.Fatalf("pauses = %+v, want %s", pauses, account)
	}
	got := pauses[i]
	if !got.PausedAt.Equal(at) || !got.Until.Equal(until) || got.Reason == "" || !got.LastProbeAt.Equal(at) {
		t.Fatalf("pause = %+v, want the stored pause with the refused build counted as today's try", got)
	}

	again, err := store.StartPause(ctx, dispatcher.GitHubMinutesPause{
		Account: account, PausedAt: at.Add(time.Hour), Until: until.AddDate(0, 1, 0), Reason: "other",
	}, at.Add(time.Hour))
	if err != nil || again {
		t.Fatalf("second StartPause = %v, %v, want no replacement while active", again, err)
	}

	probeAt := at.Add(24 * time.Hour)
	if err := store.RecordProbe(ctx, account, "octo/private", "FRG-1", "https://github.com/octo/private/actions/runs/9", probeAt); err != nil {
		t.Fatal(err)
	}
	pauses, err = store.Pauses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i = slices.IndexFunc(pauses, func(p dispatcher.GitHubMinutesPause) bool { return p.Account == account })
	if i < 0 {
		t.Fatalf("pauses = %+v, want %s", pauses, account)
	}
	got = pauses[i]
	if !got.LastProbeAt.Equal(probeAt) || got.ProbeRepo != "octo/private" || got.ProbeRunID != "FRG-1" || got.ProbeRunURL == "" {
		t.Fatalf("pause after probe = %+v", got)
	}

	if err := store.ClearPause(ctx, account); err != nil {
		t.Fatal(err)
	}
	pauses, err = store.Pauses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(pauses, func(p dispatcher.GitHubMinutesPause) bool { return p.Account == account }) {
		t.Fatalf("pauses = %+v, want %s cleared", pauses, account)
	}
}

func TestGitHubMinutesKeepsAccountsSeparateAndReplacesAnExpiredPause(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	store := NewGitHubMinutes(client)
	one, two := strings.ToLower(fresh("one")), strings.ToLower(fresh("two"))
	t.Cleanup(func() {
		_ = store.doc(one).Delete(context.Background())
		_ = store.doc(two).Delete(context.Background())
	})
	at := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	expired := at.Add(-time.Hour)
	if _, err := store.StartPause(ctx, dispatcher.GitHubMinutesPause{Account: one, PausedAt: at.Add(-48 * time.Hour), Until: expired}, at.Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartPause(ctx, dispatcher.GitHubMinutesPause{Account: two, PausedAt: at, Until: at.Add(48 * time.Hour)}, at); err != nil {
		t.Fatal(err)
	}
	replaced := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	created, err := store.StartPause(ctx, dispatcher.GitHubMinutesPause{Account: one, PausedAt: at, Until: replaced, Reason: "new"}, at)
	if err != nil || !created {
		t.Fatalf("replace = %v, %v, want created", created, err)
	}
	if err := store.ClearPause(ctx, one); err != nil {
		t.Fatal(err)
	}
	pauses, err := store.Pauses(ctx)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(pauses, func(p dispatcher.GitHubMinutesPause) bool { return p.Account == two })
	if i < 0 || pauses[i].Account != two {
		t.Fatalf("pauses = %+v, want %s left alone", pauses, two)
	}
	if slices.ContainsFunc(pauses, func(p dispatcher.GitHubMinutesPause) bool { return p.Account == one }) {
		t.Fatalf("pauses = %+v, want %s cleared", pauses, one)
	}
}
