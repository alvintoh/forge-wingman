package store

import (
	"context"
	"errors"
	"reflect"
	"strconv"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/money"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

func TestReshapeDispatchIDMapping(t *testing.T) {
	for _, tc := range []struct {
		id   string
		want reshapedPath
		ok   bool
	}{
		{"notice-abc", reshapedPath{"notice", "notices", "abc"}, true},
		{"webhook-s1", reshapedPath{"webhook", "webhook_sessions", "s1"}, true},
		{"session-T1", reshapedPath{"session", "session_bindings", "T1"}, true},
		{"rejected-T2", reshapedPath{"rejected", "rejected_tickets", "T2"}, true},
		{"unfound-owner_repo#12", reshapedPath{"unfound", "unfound_prs", "owner_repo#12"}, true},
		{"ruleset-required-x", reshapedPath{"ruleset", "ruleset_marks", "x"}, true},
		{"ledger", reshapedPath{"ledger", "settings", "ledger"}, true},
		{"breaker", reshapedPath{"breaker", "settings", "breaker"}, true},
		{"poll", reshapedPath{"poll", "settings", "poll"}, true},
		{"peak-mode", reshapedPath{"peak-mode", "settings", "peak-mode"}, true},
		{"auto-merge", reshapedPath{"auto-merge", "settings", "auto-merge"}, true},
		{"open-rewrites", reshapedPath{"open-rewrites", "settings", "open-rewrites"}, true},
		{"phase-wake", reshapedPath{"phase-wake", "settings", "phase-wake"}, true},
		{"autonomy", reshapedPath{}, false},
		{"x-notice-abc", reshapedPath{}, false},
		{"notice-", reshapedPath{}, false},
		{"poll-interval", reshapedPath{}, false},
	} {
		got, ok := reshapeDispatchID(tc.id)
		if ok != tc.ok || got != tc.want {
			t.Errorf("reshapeDispatchID(%q) = %+v, %v; want %+v, %v", tc.id, got, ok, tc.want, tc.ok)
		}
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

func put(t *testing.T, ref *firestore.DocumentRef, data map[string]any) {
	t.Helper()
	if _, err := ref.Set(context.Background(), data); err != nil {
		t.Fatal(err)
	}
}

// wipe removes the documents now and after the test.
func wipe(t *testing.T, refs ...*firestore.DocumentRef) {
	t.Helper()
	del := func() {
		for _, r := range refs {
			_, _ = r.Delete(context.Background())
		}
	}
	del()
	t.Cleanup(del)
}

func TestMarkSeesAMarkerEitherPathHoldsAndWritesTheNewOne(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	markers := NewMarkers(client)
	for _, tc := range []struct {
		name string
		old  bool
	}{{"marker at the old path", true}, {"marker at the new path", false}} {
		session, ticket := fresh("session"), fresh("ABC-60")
		cur := client.Collection(webhookSessionsCollection).Doc(session)
		old := legacyDoc(client, webhookPrefix, session)
		binding := client.Collection(sessionBindingsCollection).Doc(ticket)
		wipe(t, cur, old, binding, legacyDoc(client, sessionBindingPrefix, ticket))
		seeded := cur
		if tc.old {
			seeded = old
		}
		put(t, seeded, map[string]any{sessionIDField: session})
		if created, err := markers.Mark(ctx, session, ticket, queueAt); err != nil || created {
			t.Fatalf("%s: Mark = %v, %v, want already marked", tc.name, created, err)
		}
		if tc.old && exists(t, cur) {
			t.Fatalf("%s: a second marker was created at the new path", tc.name)
		}
		if exists(t, binding) {
			t.Fatalf("%s: the binding was written for a delivery already marked", tc.name)
		}
	}

	session, ticket := fresh("session"), fresh("ABC-61")
	wipe(t, client.Collection(webhookSessionsCollection).Doc(session), legacyDoc(client, webhookPrefix, session),
		client.Collection(sessionBindingsCollection).Doc(ticket), legacyDoc(client, sessionBindingPrefix, ticket))
	if created, err := markers.Mark(ctx, session, ticket, queueAt); err != nil || !created {
		t.Fatalf("Mark = %v, %v", created, err)
	}
	if exists(t, legacyDoc(client, webhookPrefix, session)) || exists(t, legacyDoc(client, sessionBindingPrefix, ticket)) {
		t.Fatal("Mark wrote a document under the dispatch collection")
	}
	if !exists(t, client.Collection(sessionBindingsCollection).Doc(ticket)) {
		t.Fatal("Mark did not bind the ticket at the new path")
	}
}

func TestUnmarkDeletesBothPaths(t *testing.T) {
	_, client := queue(t)
	session := fresh("session")
	cur := client.Collection(webhookSessionsCollection).Doc(session)
	old := legacyDoc(client, webhookPrefix, session)
	wipe(t, cur, old)
	put(t, cur, map[string]any{})
	put(t, old, map[string]any{})
	if err := NewMarkers(client).Unmark(context.Background(), session); err != nil {
		t.Fatal(err)
	}
	if exists(t, cur) || exists(t, old) {
		t.Fatalf("Unmark left a marker: new %v, old %v", exists(t, cur), exists(t, old))
	}
}

func TestSessionFallsBackToTheOldBindingAlone(t *testing.T) {
	q, client := queue(t)
	ticket := fresh("ABC-62")
	cur := client.Collection(sessionBindingsCollection).Doc(ticket)
	old := legacyDoc(client, sessionBindingPrefix, ticket)
	wipe(t, cur, old)
	put(t, old, map[string]any{sessionIDField: "old-session"})
	if got, err := q.Session(context.Background(), ticket); err != nil || got != "old-session" {
		t.Fatalf("Session = %q, %v, want the old binding", got, err)
	}
}

func TestRejectWritesTheNewPathAndEnqueueClearsBoth(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	run := queuedRun(fresh("ABC-63"), 2)
	cur := client.Collection(rejectedTicketsCollection).Doc(run.RunID)
	old := legacyDoc(client, rejectedPrefix, run.RunID)
	forget(t, client, run.RunID)
	wipe(t, cur, old)
	if err := q.Reject(ctx, dispatcher.Rejection{Ticket: run.RunID, Reason: dispatcher.RefusalModelNotOptedIn, At: queueAt}); err != nil {
		t.Fatal(err)
	}
	if !exists(t, cur) || exists(t, old) {
		t.Fatalf("Reject wrote new %v, old %v", exists(t, cur), exists(t, old))
	}
	put(t, old, map[string]any{"reason": "x"})
	if err := q.Enqueue(ctx, run); err != nil {
		t.Fatal(err)
	}
	if exists(t, cur) || exists(t, old) {
		t.Fatalf("Enqueue left a refusal: new %v, old %v", exists(t, cur), exists(t, old))
	}
}

func TestMarkUnfoundSeesEitherPathAndWritesTheNewOne(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	r := NewRewrites(client)
	repo := fresh("rewrites-legacy")
	id := unfoundDocID(repo, unclaimedPR)
	cur := client.Collection(unfoundPRsCollection).Doc(id)
	old := legacyDoc(client, unfoundPrefix, id)
	wipe(t, cur, old)
	put(t, old, map[string]any{unfoundAtField: mergeAt})
	if first, err := r.MarkUnfound(ctx, repo, unclaimedPR, mergeAt); err != nil || first {
		t.Fatalf("MarkUnfound = %v, %v, want an old marker to count", first, err)
	}
	if exists(t, cur) {
		t.Fatal("MarkUnfound wrote a second marker at the new path")
	}
	if _, err := old.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if first, err := r.MarkUnfound(ctx, repo, unclaimedPR, mergeAt); err != nil || !first {
		t.Fatalf("MarkUnfound = %v, %v", first, err)
	}
	if !exists(t, cur) || exists(t, old) {
		t.Fatalf("MarkUnfound wrote new %v, old %v", exists(t, cur), exists(t, old))
	}
}

func TestRulesetMarkIsSeenAtEitherPathAndWrittenAtTheNewOne(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	m := NewRulesetMarks(client)
	repo := "Octo/" + fresh("Legacy")
	old := legacyDoc(client, rulesetMarkPrefix, projectDocID(repo))
	wipe(t, m.doc(repo), old)
	put(t, old, map[string]any{markedAtField: noticeAt})
	if seen, err := m.SeenRequired(ctx, repo); err != nil || !seen {
		t.Fatalf("SeenRequired = %v, %v, want an old mark to count", seen, err)
	}
	if _, err := old.Delete(ctx); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkRequired(ctx, repo, noticeAt); err != nil {
		t.Fatal(err)
	}
	if !exists(t, m.doc(repo)) || exists(t, old) {
		t.Fatalf("MarkRequired wrote new %v, old %v", exists(t, m.doc(repo)), exists(t, old))
	}
}

func TestNoticesAreRaisedAndClearedAtBothPathsAndWrittenAtTheNewOne(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	n := NewNotices(client)
	id := fresh("legacy-notice")
	old := legacyDoc(client, noticePrefix, id)
	wipe(t, n.doc(id), old)
	notice := dispatcher.Notice{ID: id, Class: "c", Detail: "d", Link: "l"}
	put(t, old, noticeData(notice, noticeAt))
	if err := n.Raise(ctx, notice, noticeAt); err != nil {
		t.Fatal(err)
	}
	if exists(t, n.doc(id)) {
		t.Fatal("Raise created a second notice beside the old one")
	}
	if err := n.Clear(ctx, id); err != nil {
		t.Fatal(err)
	}
	if exists(t, old) {
		t.Fatal("Clear left the old notice")
	}
	if err := n.Raise(ctx, notice, noticeAt); err != nil {
		t.Fatal(err)
	}
	if !exists(t, n.doc(id)) || exists(t, old) {
		t.Fatalf("Raise wrote new %v, old %v", exists(t, n.doc(id)), exists(t, old))
	}
}

func TestClaimTakesANoticeOnlyTheOldPathHoldsAndMovesIt(t *testing.T) {
	n, client := noticesOver(t)
	id := fresh("legacy-claim")
	old := legacyDoc(client, noticePrefix, id)
	wipe(t, n.doc(id), old)
	put(t, old, noticeData(dispatcher.Notice{ID: id, Class: "c", Detail: "d", Link: "l"}, noticeAt))
	staleBefore := noticeAt.Add(-time.Hour)
	if got := claimedIDs(t, n, noticeAt, staleBefore, id); len(got) != 1 {
		t.Fatalf("claimed %v, want the old notice once", got)
	}
	if exists(t, old) {
		t.Fatal("the old notice stayed beside its claimed copy")
	}
	snap, err := n.doc(id).Get(context.Background())
	if err != nil || snap.Data()[noticeStateField] != noticeClaimed {
		t.Fatalf("new notice = %v, %v, want it claimed", snap, err)
	}
	if got := claimedIDs(t, n, noticeAt, staleBefore, id); len(got) != 0 {
		t.Fatalf("a second claim took %v again", got)
	}
}

func TestClaimDoesNotTakeANoticeTheNewPathAlreadyHolds(t *testing.T) {
	n, client := noticesOver(t)
	id := fresh("both-claim")
	old := legacyDoc(client, noticePrefix, id)
	wipe(t, n.doc(id), old)
	data := noticeData(dispatcher.Notice{ID: id, Class: "c"}, noticeAt)
	put(t, old, data)
	posted := noticeData(dispatcher.Notice{ID: id, Class: "c"}, noticeAt)
	posted[noticeStateField] = noticePosted
	put(t, n.doc(id), posted)
	if got := claimedIDs(t, n, noticeAt, noticeAt.Add(-time.Hour), id); len(got) != 0 {
		t.Fatalf("claimed %v, want a notice the new path holds as posted left alone", got)
	}
	// A pending notice at both paths is claimed once, from the new one.
	put(t, n.doc(id), data)
	if got := claimedIDs(t, n, noticeAt, noticeAt.Add(-time.Hour), id); len(got) != 1 {
		t.Fatalf("claimed %v, want one claim for a notice at both paths", got)
	}
}

func TestLedgerIsReadFromTheOldPathAndWrittenToTheNewOne(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	cur := client.Collection(settingsCollection).Doc(ledgerDocID)
	old := legacyDoc(client, "", ledgerDocID)
	wipe(t, cur, old)
	before := ledgerDoc{N: 3, StableRuns: 4, Reservations: map[string]reservationEntry{
		"ABC-1#0#build": {RunnerMinutes: 7, TicketID: "ABC-1"},
	}}
	if _, err := old.Set(ctx, before); err != nil {
		t.Fatal(err)
	}
	got, err := q.ledgerOutsideTx(ctx)
	if err != nil || got.N != 3 || len(got.Reservations) != 1 {
		t.Fatalf("ledgerOutsideTx = %+v, %v, want the old ledger", got, err)
	}
	if err := q.AdoptRunsAtOnce(ctx, 5); err != nil {
		t.Fatal(err)
	}
	snap, err := cur.Get(ctx)
	if err != nil {
		t.Fatalf("the ledger was not written to its new path: %v", err)
	}
	var after ledgerDoc
	if err := snap.DataTo(&after); err != nil || after.N != 5 || !reflect.DeepEqual(after.Reservations, before.Reservations) {
		t.Fatalf("new ledger = %+v, %v, want N 5 with the old reservations kept", after, err)
	}
	oldSnap, err := old.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var oldAfter ledgerDoc
	if err := oldSnap.DataTo(&oldAfter); err != nil || oldAfter.N != 3 {
		t.Fatalf("the old ledger changed: %+v, %v", oldAfter, err)
	}
}

func TestBreakerIsReadAtEitherPathTrippedOnceAndResetAtBoth(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	b := NewBreaker(client)
	wipe(t, b.doc(), b.legacyDoc())
	put(t, b.legacyDoc(), map[string]any{runIDField: "ABC-1", classField: "old"})
	if tripped, err := b.Tripped(ctx); err != nil || !tripped {
		t.Fatalf("Tripped = %v, %v, want an old breaker to hold", tripped, err)
	}
	if err := b.Trip(ctx, "ABC-2", "new", noticeAt); err != nil {
		t.Fatal(err)
	}
	if exists(t, b.doc()) {
		t.Fatal("Trip created a second breaker beside the old one")
	}
	if err := b.Reset(ctx); err != nil {
		t.Fatal(err)
	}
	if exists(t, b.legacyDoc()) {
		t.Fatal("Reset left the old breaker")
	}
	if err := b.Trip(ctx, "ABC-3", "new", noticeAt); err != nil {
		t.Fatal(err)
	}
	if !exists(t, b.doc()) || exists(t, b.legacyDoc()) {
		t.Fatalf("Trip wrote new %v, old %v", exists(t, b.doc()), exists(t, b.legacyDoc()))
	}
}

func TestSettingsAreReadFromTheOldPathAndKeepWhatItHeldWhenWritten(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()

	peak := NewPeakModes(client)
	wipe(t, peak.doc(), legacyDoc(client, "", peakModeDocID))
	put(t, legacyDoc(client, "", peakModeDocID), map[string]any{modeField: string(dispatcher.PeakAlways)})
	if got, err := peak.Mode(ctx); err != nil || got != dispatcher.PeakAlways {
		t.Fatalf("Mode = %q, %v, want the old document's mode", got, err)
	}
	if err := peak.Set(ctx, dispatcher.PeakOffPeakOnly, noticeAt); err != nil {
		t.Fatal(err)
	}
	if got, _ := peak.Mode(ctx); got != dispatcher.PeakOffPeakOnly {
		t.Fatalf("Mode = %q after Set, want the new document to win", got)
	}

	poll := NewPollClock(client)
	wipe(t, poll.doc(), legacyDoc(client, "", pollClockDocID))
	put(t, legacyDoc(client, "", pollClockDocID), map[string]any{lastScheduledField: noticeAt})
	if err := poll.MarkPolled(ctx, false); err != nil {
		t.Fatal(err)
	}
	if times, err := poll.Times(ctx); err != nil || !times.LastScheduled.Equal(noticeAt) || times.LastPoll.IsZero() {
		t.Fatalf("Times = %+v, %v, want the old scheduled time kept beside the new poll", times, err)
	}

	auto := NewAutoMergeSwitches(client)
	wipe(t, auto.doc(), auto.legacyDoc())
	put(t, auto.legacyDoc(), map[string]any{enabledField: true, escapedPRField: int64(9), escapedRepoField: "o/r"})
	if err := auto.SetEnabled(ctx, false, noticeAt); err != nil {
		t.Fatal(err)
	}
	if state, err := auto.State(ctx); err != nil || !state.Latched {
		t.Fatalf("State = %+v, %v, want the old escape latch kept", state, err)
	}
	if exists(t, auto.legacyDoc()) == false {
		t.Fatal("the old auto-merge document was deleted by a write")
	}
}

func TestPhaseWakeReleaseClearsTheOldPathToo(t *testing.T) {
	client := phaseWakeClient(t)
	ctx := context.Background()
	w := NewPhaseWakes(client)
	at := time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)
	wipe(t, w.legacyDoc())
	put(t, w.legacyDoc(), map[string]any{wokeAtField: at})
	if claimed, err := w.Claim(ctx, at.Add(time.Second), time.Minute); err != nil || claimed {
		t.Fatalf("Claim = %v, %v, want an old wake to count", claimed, err)
	}
	if err := w.Release(ctx, at); err != nil {
		t.Fatal(err)
	}
	if exists(t, w.legacyDoc()) {
		t.Fatal("Release left the old wake")
	}
}

func TestOpenRewritesReadTheOldDocument(t *testing.T) {
	_, client := queue(t)
	o := NewOpenRewrites(client)
	old := legacyDoc(client, "", openRewritesDocID)
	wipe(t, o.doc(), old)
	if _, err := o.ops.get(context.Background()); err != nil {
		t.Fatal(err)
	}
	put(t, old, map[string]any{"k": "v"})
	got, err := o.ops.get(context.Background())
	if err != nil || got["k"] != "v" {
		t.Fatalf("get = %v, %v, want the old document", got, err)
	}
	err = o.ops.write(context.Background(), func(row map[string]any) map[string]any {
		row["k2"] = "v2"
		return row
	})
	if err != nil {
		t.Fatal(err)
	}
	snap, err := o.doc().Get(context.Background())
	if err != nil || snap.Data()["k"] != "v" || snap.Data()["k2"] != "v2" {
		t.Fatalf("new document = %v, %v, want the old fields kept", snap, err)
	}
}

// reshapeClient is an emulator client on a project of its own, so counts over
// the whole dispatch collection are exact.
func reshapeClient(t *testing.T) *firestore.Client {
	t.Helper()
	queue(t)
	client, err := firestore.NewClient(context.Background(), "reshape-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func TestReshapeDispatchCopiesEachKindOnceAndNeverOverwritesOrDeletes(t *testing.T) {
	client := reshapeClient(t)
	ctx := context.Background()
	old := map[string]map[string]any{
		"notice-n1": {"class": "c"}, "webhook-s1": {"session_id": "s1"}, "session-T1": {"session_id": "s1"},
		"rejected-T2": {"reason": "r"}, "unfound-o#r#12": {"unfound_at": noticeAt}, "ruleset-required-x": {"marked_at": noticeAt},
		"ledger": {"n": int64(2)}, "breaker": {"run_id": "r"}, "poll": {"last_poll_at": noticeAt},
		"peak-mode": {"mode": "m"}, "auto-merge": {"enabled": true}, "open-rewrites": {"k": "v"}, "phase-wake": {"woke_at": noticeAt},
		"autonomy": {"level": int64(1)},
	}
	for id, data := range old {
		put(t, client.Collection(dispatchCollection).Doc(id), data)
	}
	newer := map[string]any{"enabled": false}
	put(t, client.Collection(settingsCollection).Doc("auto-merge"), newer)

	dry, err := ReshapeDispatch(ctx, client, true)
	if err != nil {
		t.Fatal(err)
	}
	if dry.Kinds["notice"] != (ReshapeCounts{Found: 1, Copied: 1}) || dry.Kinds["auto-merge"] != (ReshapeCounts{Found: 1, Present: 1, After: 1}) {
		t.Fatalf("dry run counts = %+v", dry.Kinds)
	}
	if exists(t, client.Collection(noticesCollection).Doc("n1")) {
		t.Fatal("a dry run wrote a document")
	}

	res, err := ReshapeDispatch(ctx, client, false)
	if err != nil {
		t.Fatal(err)
	}
	copied := 0
	for kind, c := range res.Kinds {
		copied += c.Copied
		if c.After != c.Found {
			t.Errorf("%s after = %d, want %d", kind, c.After, c.Found)
		}
	}
	if copied != 12 || !reflect.DeepEqual(res.Unmapped, []string{"autonomy"}) {
		t.Fatalf("copied %d, unmapped %v; want 12 and [autonomy]; kinds %+v", copied, res.Unmapped, res.Kinds)
	}
	for id, data := range old {
		to, ok := reshapeDispatchID(id)
		if !ok {
			continue
		}
		snap, err := client.Collection(to.Collection).Doc(to.ID).Get(ctx)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		want := data
		if id == "auto-merge" {
			want = newer
		}
		if !reflect.DeepEqual(snap.Data(), want) {
			t.Errorf("%s: new data %v, want %v", id, snap.Data(), want)
		}
		if !exists(t, client.Collection(dispatchCollection).Doc(id)) {
			t.Errorf("%s: the old document was deleted", id)
		}
	}
	again, err := ReshapeDispatch(ctx, client, false)
	if err != nil {
		t.Fatal(err)
	}
	for kind, c := range again.Kinds {
		if c.Copied != 0 || c.Present != c.Found {
			t.Errorf("second run %s = %+v, want nothing copied", kind, c)
		}
	}
}

func TestVerifyReshapedFailsOnAMissingOrDifferingDocument(t *testing.T) {
	client := reshapeClient(t)
	ctx := context.Background()
	ref := client.Collection(noticesCollection).Doc("n1")
	if err := verifyReshaped(ctx, []reshapedDoc{{ref, map[string]any{"class": "c"}}}); !errors.Is(err, ErrReshapeMismatch) {
		t.Fatalf("missing: err = %v, want ErrReshapeMismatch", err)
	}
	put(t, ref, map[string]any{"class": "other"})
	if err := verifyReshaped(ctx, []reshapedDoc{{ref, map[string]any{"class": "c"}}}); !errors.Is(err, ErrReshapeMismatch) {
		t.Fatalf("differs: err = %v, want ErrReshapeMismatch", err)
	}
	if err := verifyReshaped(ctx, []reshapedDoc{{ref, map[string]any{"class": "other"}}}); err != nil {
		t.Fatalf("equal: err = %v", err)
	}
}

func TestReadLedgerFallsBackToTheOldPathInsideATransaction(t *testing.T) {
	q, client := queue(t)
	cur := client.Collection(settingsCollection).Doc(ledgerDocID)
	old := legacyDoc(client, "", ledgerDocID)
	wipe(t, cur, old)
	if _, err := old.Set(context.Background(), ledgerDoc{N: 6}); err != nil {
		t.Fatal(err)
	}
	var got ledgerDoc
	err := client.RunTransaction(context.Background(), func(_ context.Context, tx *firestore.Transaction) error {
		var err error
		got, err = q.readLedger(tx, cur)
		return err
	})
	if err != nil || got.N != 6 {
		t.Fatalf("readLedger = %+v, %v, want the old ledger", got, err)
	}
}

func TestSessionReturnsTheLaterOfTheTwoBindings(t *testing.T) {
	q, client := queue(t)
	ticket := fresh("ABC-64")
	cur := client.Collection(sessionBindingsCollection).Doc(ticket)
	old := legacyDoc(client, sessionBindingPrefix, ticket)
	wipe(t, cur, old)
	earlier, later := noticeAt, noticeAt.Add(time.Hour)
	for _, tc := range []struct {
		name            string
		curAt, oldAt    time.Time
		curSess, oldSes string
		want            string
	}{
		{"old binding newer", earlier, later, "new-session", "old-session", "old-session"},
		{"new binding newer", later, earlier, "new-session", "old-session", "new-session"},
	} {
		put(t, cur, map[string]any{sessionIDField: tc.curSess, receivedAtField: tc.curAt})
		put(t, old, map[string]any{sessionIDField: tc.oldSes, receivedAtField: tc.oldAt})
		if got, err := q.Session(context.Background(), ticket); err != nil || got != tc.want {
			t.Fatalf("%s: Session = %q, %v, want %q", tc.name, got, err, tc.want)
		}
	}
}

func TestLedgerCallersAdoptAnOldOnlyLedgerAndLeaveItUnchanged(t *testing.T) {
	q, client := queue(t)
	ctx := context.Background()
	cur := client.Collection(settingsCollection).Doc(ledgerDocID)
	old := legacyDoc(client, "", ledgerDocID)
	wipe(t, cur, old)
	claim := func(t *testing.T) (string, string) {
		t.Helper()
		run := queuedRun(fresh("legacy-ledger"), 1)
		forget(t, client, run.RunID)
		if err := q.Enqueue(ctx, run); err != nil {
			t.Fatal(err)
		}
		if ok, _, err := q.TryClaim(ctx, run.RunID, queueAt, generousBudget, openFacts, dispatcher.Reservation{ProviderCost: money.Dollar}); err != nil || !ok {
			t.Fatalf("claim: ok %v, err %v", ok, err)
		}
		return run.RunID, reservationKey(run.RunID, 0, dispatcher.StageBuild)
	}
	for _, tc := range []struct {
		name string
		call func(id, key string, entry reservationEntry) error
		kept bool
	}{
		{"Release", func(id, _ string, _ reservationEntry) error { return q.Release(ctx, id, queueAt.Add(time.Minute)) }, false},
		{"Stop", func(id, _ string, _ reservationEntry) error {
			return q.Stop(ctx, id, runner.StopPlanStageFailed, "d", queueAt.Add(time.Minute))
		}, false},
		{"Settle", func(id, _ string, _ reservationEntry) error { return q.Settle(ctx, id, attemptOf(0)) }, false},
		{"releaseIfSettled", func(id, key string, _ reservationEntry) error {
			if _, err := client.Collection(runsCollection).Doc(id).Delete(ctx); err != nil {
				return err
			}
			_, err := q.releaseIfSettled(ctx, key, queueAt.Add(240*time.Hour), dispatcher.AbandonWindows{Plan: time.Minute, Build: time.Minute})
			return err
		}, false},
		{"RecordStageRunURL", func(id, _ string, e reservationEntry) error {
			return q.RecordStageRunURL(ctx, dispatcher.Claim{RunID: id, Stage: dispatcher.StageBuild, ClaimedAt: e.ClaimedAt}, "https://example.test/run/1")
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetLedger(t, client, 1)
			id, key := claim(t)
			snap, err := cur.Get(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var held ledgerDoc
			if err := snap.DataTo(&held); err != nil {
				t.Fatal(err)
			}
			if _, err := old.Set(ctx, snap.Data()); err != nil {
				t.Fatal(err)
			}
			if _, err := cur.Delete(ctx); err != nil {
				t.Fatal(err)
			}
			if err := tc.call(id, key, held.Reservations[key]); err != nil {
				t.Fatal(err)
			}
			after, err := cur.Get(ctx)
			if err != nil {
				t.Fatalf("settings/ledger was not written: %v", err)
			}
			var got ledgerDoc
			if err := after.DataTo(&got); err != nil {
				t.Fatal(err)
			}
			if _, has := got.Reservations[key]; has != tc.kept {
				t.Fatalf("reservation held = %v, want %v", has, tc.kept)
			}
			if tc.kept && got.Reservations[key].StageRunURL == "" {
				t.Fatal("the stage run URL was not recorded on the adopted ledger")
			}
			oldAfter, err := old.Get(ctx)
			if err != nil || !reflect.DeepEqual(oldAfter.Data(), snap.Data()) {
				t.Fatalf("dispatch/ledger changed: %v, %v", oldAfter.Data(), err)
			}
		})
	}
}

func TestRecordEscapeAdoptsAnOldOnlySwitch(t *testing.T) {
	_, client := queue(t)
	ctx := context.Background()
	auto := NewAutoMergeSwitches(client)
	wipe(t, auto.doc(), auto.legacyDoc())
	put(t, auto.legacyDoc(), map[string]any{enabledField: false})
	fresh, err := auto.RecordEscape(ctx, dispatcher.MergeEscape{Repo: "o/r", PR: 5, By: 6, Reason: "r", At: noticeAt})
	if err != nil || !fresh {
		t.Fatalf("RecordEscape = %v, %v", fresh, err)
	}
	got, err := auto.Read(ctx)
	if err != nil || got.Enabled {
		t.Fatalf("Read = %+v, %v, want the old switch (off) kept beside the escape", got, err)
	}
}

func TestPostedAndUnclaimMoveAnOldOnlyNoticeToTheNewPath(t *testing.T) {
	n, client := noticesOver(t)
	ctx := context.Background()
	id := fresh("legacy-posted")
	old := legacyDoc(client, noticePrefix, id)
	wipe(t, n.doc(id), old)
	claimed := noticeData(dispatcher.Notice{ID: id, Class: "c"}, noticeAt)
	claimed[noticeStateField] = noticeClaimed
	claimed[claimedAtField] = noticeAt
	for _, tc := range []struct {
		name  string
		call  func() error
		state string
	}{
		{"Unclaim", func() error { return n.Unclaim(ctx, id) }, noticePending},
		{"Posted", func() error { return n.Posted(ctx, id, noticeAt) }, noticePosted},
	} {
		put(t, old, claimed)
		if _, err := n.doc(id).Delete(ctx); err != nil {
			t.Fatal(err)
		}
		if err := tc.call(); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if exists(t, old) {
			t.Fatalf("%s left the old document", tc.name)
		}
		snap, err := n.doc(id).Get(ctx)
		if err != nil || snap.Data()[noticeStateField] != tc.state || snap.Data()[classField] != "c" {
			t.Fatalf("%s: new notice = %v, %v, want state %s with its data", tc.name, snap, err, tc.state)
		}
		if _, has := snap.Data()[claimedAtField]; has {
			t.Fatalf("%s kept claimed_at", tc.name)
		}
	}
	if err := n.Posted(ctx, id, noticeAt.Add(time.Hour)); err != nil {
		t.Fatalf("Posted on a notice at the new path: %v", err)
	}
}

func TestMarkRequiredKeepsTheTimeOfAnOldOnlyMark(t *testing.T) {
	_, client := queue(t)
	m := NewRulesetMarks(client)
	repo := "Octo/" + fresh("OldMark")
	old := legacyDoc(client, rulesetMarkPrefix, projectDocID(repo))
	wipe(t, m.doc(repo), old)
	put(t, old, map[string]any{markedAtField: noticeAt})
	if err := m.MarkRequired(context.Background(), repo, noticeAt.Add(24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	snap, err := m.doc(repo).Get(context.Background())
	if err != nil || !snap.Data()[markedAtField].(time.Time).Equal(noticeAt) {
		t.Fatalf("new mark = %v, %v, want the old marked_at", snap, err)
	}
}

func TestReshapeShortfallNamesAKindMissingDocuments(t *testing.T) {
	ok := ReshapeResult{Kinds: map[string]ReshapeCounts{"notice": {Found: 2, After: 2}, "ledger": {Found: 1, After: 1}}}
	if err := ok.shortfall(); err != nil {
		t.Fatalf("shortfall = %v, want none", err)
	}
	short := ReshapeResult{Kinds: map[string]ReshapeCounts{"notice": {Found: 2, After: 1}}}
	if err := short.shortfall(); !errors.Is(err, ErrReshapeMismatch) {
		t.Fatalf("shortfall = %v, want ErrReshapeMismatch", err)
	}
}

func TestASecondReshapeCopiesNothingAndWritesNothing(t *testing.T) {
	client := reshapeClient(t)
	ctx := context.Background()
	put(t, client.Collection(dispatchCollection).Doc("notice-n1"), map[string]any{"class": "c"})
	put(t, client.Collection(dispatchCollection).Doc("ledger"), map[string]any{"n": int64(1)})
	if _, err := ReshapeDispatch(ctx, client, false); err != nil {
		t.Fatal(err)
	}
	cur := client.Collection(noticesCollection).Doc("n1")
	if _, err := cur.Set(ctx, map[string]any{"class": "changed"}); err != nil {
		t.Fatal(err)
	}
	again, err := ReshapeDispatch(ctx, client, false)
	if err != nil {
		t.Fatal(err)
	}
	for kind, c := range again.Kinds {
		if c.Copied != 0 || c.Present != c.Found {
			t.Errorf("%s = %+v, want nothing copied", kind, c)
		}
	}
	if snap, _ := cur.Get(ctx); snap.Data()["class"] != "changed" {
		t.Fatalf("the second run overwrote the new document: %v", snap.Data())
	}
}
