package store

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestNewPathOfMapsEachOldIDToItsKindOrNothing(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want newPath
		ok   bool
	}{
		{"notice-abc", newPath{"notice", "notices", "abc"}, true},
		{"webhook-s1", newPath{"webhook", "webhook_sessions", "s1"}, true},
		{"session-T1", newPath{"session", "session_bindings", "T1"}, true},
		{"rejected-T2", newPath{"rejected", "rejected_tickets", "T2"}, true},
		{"unfound-owner_repo#12", newPath{"unfound", "unfound_prs", "owner_repo#12"}, true},
		{"ruleset-required-x", newPath{"ruleset", "ruleset_marks", "x"}, true},
		{"ledger", newPath{"ledger", "settings", "ledger"}, true},
		{"breaker", newPath{"breaker", "settings", "breaker"}, true},
		{"poll", newPath{"poll", "settings", "poll"}, true},
		{"peak-mode", newPath{"peak-mode", "settings", "peak-mode"}, true},
		{"auto-merge", newPath{"auto-merge", "settings", "auto-merge"}, true},
		{"open-rewrites", newPath{"open-rewrites", "settings", "open-rewrites"}, true},
		{"phase-wake", newPath{"phase-wake", "settings", "phase-wake"}, true},
		{"autonomy", newPath{}, false},
		{"x-notice-abc", newPath{}, false},
		{"notice-", newPath{}, false},
		{"poll-interval", newPath{}, false},
	} {
		got, ok := newPathOf(tc.id)
		if got != tc.want || ok != tc.ok {
			t.Errorf("newPathOf(%q) = %+v, %v; want %+v, %v", tc.id, got, ok, tc.want, tc.ok)
		}
	}
}

// cleanupClient is an emulator client on a project of its own, so counts over
// the whole old collection are exact.
func cleanupClient(t *testing.T) *firestore.Client {
	t.Helper()
	queue(t)
	client, err := firestore.NewClient(context.Background(), "cleanup-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func put(t *testing.T, ref *firestore.DocumentRef, data map[string]any) {
	t.Helper()
	if _, err := ref.Set(context.Background(), data); err != nil {
		t.Fatal(err)
	}
}

func exists(t *testing.T, ref *firestore.DocumentRef) bool {
	t.Helper()
	_, err := ref.Get(context.Background())
	if err != nil && status.Code(err) != codes.NotFound {
		t.Fatal(err)
	}
	return err == nil
}

// oldIDs are one old document of every kind, with the path each lives at now.
var oldIDs = map[string][2]string{
	"notice-n1":          {noticesCollection, "n1"},
	"webhook-s1":         {webhookSessionsCollection, "s1"},
	"session-T1":         {sessionBindingsCollection, "T1"},
	"rejected-T2":        {rejectedTicketsCollection, "T2"},
	"unfound-o_r#3":      {unfoundPRsCollection, "o_r#3"},
	"ruleset-required-x": {rulesetMarksCollection, "x"},
	"ledger":             {settingsCollection, "ledger"},
	"breaker":            {settingsCollection, "breaker"},
	"poll":               {settingsCollection, "poll"},
	"peak-mode":          {settingsCollection, "peak-mode"},
	"auto-merge":         {settingsCollection, "auto-merge"},
	"open-rewrites":      {settingsCollection, "open-rewrites"},
	"phase-wake":         {settingsCollection, "phase-wake"},
}

// seedCleanup writes every old document, the retired one, and each counterpart.
func seedCleanup(t *testing.T, client *firestore.Client) {
	t.Helper()
	for id, to := range oldIDs {
		put(t, client.Collection(oldDispatchCollection).Doc(id), map[string]any{"v": id})
		put(t, client.Collection(to[0]).Doc(to[1]), map[string]any{"v": id})
	}
	put(t, client.Collection(oldDispatchCollection).Doc(retiredDispatchDocID), map[string]any{"v": 1})
}

func oldLeft(t *testing.T, client *firestore.Client) int {
	t.Helper()
	docs, err := client.Collection(oldDispatchCollection).Documents(context.Background()).GetAll()
	if err != nil {
		t.Fatal(err)
	}
	return len(docs)
}

func TestCleanupDeletesEveryOldDocumentOnlyWhenEachKindIsPresentAtItsNewPath(t *testing.T) {
	client := cleanupClient(t)
	ctx := context.Background()
	seedCleanup(t, client)
	put(t, client.Collection(noticesCollection).Doc("born-new"), map[string]any{"v": 1})

	res, err := CleanupDispatch(ctx, client, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != len(oldIDs)+1 || !slices.Equal(res.Retired, []string{retiredDispatchDocID}) {
		t.Fatalf("deleted %d, retired %v; want %d and the retired document", res.Deleted, res.Retired, len(oldIDs)+1)
	}
	if got := res.Kinds["notice"]; got != (CleanupCounts{Old: 1, AtNew: 1}) {
		t.Fatalf("notice counts = %+v, want 1 old and 1 at new beside a notice born new", got)
	}
	if n := oldLeft(t, client); n != 0 {
		t.Fatalf("%d documents left under the old collection", n)
	}
	for id, to := range oldIDs {
		if !exists(t, client.Collection(to[0]).Doc(to[1])) {
			t.Errorf("%s: the document at %s/%s was deleted", id, to[0], to[1])
		}
	}
	if !exists(t, client.Collection(noticesCollection).Doc("born-new")) {
		t.Error("a document that was never old was deleted")
	}
}

func TestCleanupRefusesAndDeletesNothingWhenAnyKindIsShortByOne(t *testing.T) {
	for id, to := range oldIDs {
		t.Run(id, func(t *testing.T) {
			client := cleanupClient(t)
			seedCleanup(t, client)
			if _, err := client.Collection(to[0]).Doc(to[1]).Delete(context.Background()); err != nil {
				t.Fatal(err)
			}
			res, err := CleanupDispatch(context.Background(), client, false)
			if !errors.Is(err, ErrCleanupRefused) || res.Deleted != 0 {
				t.Fatalf("err = %v, deleted %d; want a refusal and no deletes", err, res.Deleted)
			}
			if n := oldLeft(t, client); n != len(oldIDs)+1 {
				t.Fatalf("%d old documents left, want all %d", n, len(oldIDs)+1)
			}
			if !exists(t, client.Collection(oldDispatchCollection).Doc(retiredDispatchDocID)) {
				t.Fatal("the retired document was deleted by a refusal")
			}
		})
	}
}

func TestCleanupReadFailureDeletesNothing(t *testing.T) {
	client := cleanupClient(t)
	seedCleanup(t, client)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := CleanupDispatch(ctx, client, false)
	if err == nil || errors.Is(err, ErrCleanupRefused) || res.Deleted != 0 {
		t.Fatalf("err = %v, deleted %d; want a read error and no deletes", err, res.Deleted)
	}
	if n := oldLeft(t, client); n != len(oldIDs)+1 {
		t.Fatalf("%d old documents left, want all %d", n, len(oldIDs)+1)
	}
}

func TestOldCountIncludesTheRetiredDocument(t *testing.T) {
	r := CleanupResult{Kinds: map[string]CleanupCounts{"notice": {Old: 2, AtNew: 2}, "ledger": {Old: 1, AtNew: 1}}, Retired: []string{"autonomy"}}
	if got := r.OldCount(); got != 4 {
		t.Fatalf("OldCount = %d, want 4", got)
	}
}

func TestCleanupRefusesAnIDNoKindOwns(t *testing.T) {
	client := cleanupClient(t)
	seedCleanup(t, client)
	put(t, client.Collection(oldDispatchCollection).Doc("mystery"), map[string]any{"v": 1})

	res, err := CleanupDispatch(context.Background(), client, false)
	if !errors.Is(err, ErrCleanupRefused) || !slices.Equal(res.Unmapped, []string{"mystery"}) {
		t.Fatalf("err = %v, unmapped %v; want a refusal naming mystery", err, res.Unmapped)
	}
	if n := oldLeft(t, client); n != len(oldIDs)+2 {
		t.Fatalf("%d old documents left, want %d", n, len(oldIDs)+2)
	}
}

func TestCleanupDryRunReportsAndDeletesNothing(t *testing.T) {
	client := cleanupClient(t)
	seedCleanup(t, client)

	res, err := CleanupDispatch(context.Background(), client, true)
	if err != nil {
		t.Fatal(err)
	}
	if res.Deleted != 0 || !res.Settled() || len(res.Kinds) != len(oldIDs) {
		t.Fatalf("deleted %d, settled %v, %d kinds; want a settled report of every kind", res.Deleted, res.Settled(), len(res.Kinds))
	}
	if n := oldLeft(t, client); n != len(oldIDs)+1 {
		t.Fatalf("%d old documents left after a dry run, want all %d", n, len(oldIDs)+1)
	}
	if !exists(t, client.Collection(oldDispatchCollection).Doc(retiredDispatchDocID)) {
		t.Fatal("a dry run deleted the retired document")
	}
}

func TestCleanupOfAnEmptyCollectionIsSettledAndDeletesNothing(t *testing.T) {
	client := cleanupClient(t)
	res, err := CleanupDispatch(context.Background(), client, false)
	if err != nil || res.Deleted != 0 || len(res.Kinds) != 0 {
		t.Fatalf("res = %+v, err = %v; want nothing found and nothing deleted", res, err)
	}
}
