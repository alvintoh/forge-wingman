package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

// autoMergeSwitchesOver returns AutoMergeSwitches over the emulator with no
// document, and removes the document afterwards.
func autoMergeSwitchesOver(t *testing.T) (*AutoMergeSwitches, *firestore.Client) {
	t.Helper()
	_, client := queue(t)
	doc := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID)
	_, _ = doc.Delete(context.Background())
	t.Cleanup(func() { _, _ = doc.Delete(context.Background()) })
	return NewAutoMergeSwitches(client), client
}

func TestAutoMergeSettingIsOnWhileNoneIsSet(t *testing.T) {
	a, _ := autoMergeSwitchesOver(t)
	setting, err := a.Read(context.Background())
	if err != nil || !setting.Enabled || setting.Escaped.PR != 0 {
		t.Fatalf("Read = %+v, %v, want on holding nothing with no document", setting, err)
	}
}

func TestAutoMergeSwitchSetIsReadBackAndRecordsWhen(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if err := a.SetEnabled(ctx, false, noticeAt); err != nil {
		t.Fatal(err)
	}
	if setting, err := a.Read(ctx); err != nil || setting.Enabled {
		t.Fatalf("Read = %+v, %v, want off", setting, err)
	}
	snap, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Data(); got[enabledField] != false || !got[setAtField].(time.Time).Equal(noticeAt) {
		t.Fatalf("stored = %v, want enabled false updated at %v", got, noticeAt)
	}
	if err := a.SetEnabled(ctx, true, noticeAt); err != nil {
		t.Fatal(err)
	}
	if setting, err := a.Read(ctx); err != nil || !setting.Enabled {
		t.Fatalf("Read = %+v, %v, want on after the switch back", setting, err)
	}
}

// An empty document carries nothing a renamed key could have lost, so it reads as
// no document does.
func TestAutoMergeSettingReadsOnFromAnEmptyDocument(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Set(ctx, map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if setting, err := a.Read(ctx); err != nil || !setting.Enabled {
		t.Fatalf("Read = %+v, %v, want on from an empty document", setting, err)
	}
}

// A bar stored before this setting lost it is left unread: the switch is the
// only thing that gates auto-merge, and a stale bar must not make the settings
// unreadable.
func TestAutoMergeSettingIgnoresAStoredBar(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Set(ctx, map[string]any{
		enabledField: false, "bar": int64(1), setAtField: noticeAt,
	}); err != nil {
		t.Fatal(err)
	}
	setting, err := a.Read(ctx)
	if err != nil || setting.Enabled {
		t.Fatalf("Read = %+v, %v, want off with the stored bar ignored", setting, err)
	}
}

func TestAutoMergeSettingRefusesValuesItCannotRead(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	for name, doc := range map[string]map[string]any{
		"a switch that is a string": {enabledField: "off"},
		"no switch beside set_at":   {setAtField: noticeAt},
		"no switch beside a bar":    {"bar": int64(20)},
		"no switch beside a latch":  {escapedPRField: int64(7)},
		"a renamed switch":          {"enable": true, setAtField: noticeAt},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Set(ctx, doc); err != nil {
				t.Fatal(err)
			}
			if setting, err := a.Read(ctx); err == nil {
				t.Fatalf("Read = %+v, want an error so pr-meta holds", setting)
			}
		})
	}
}

// A document the escape latch wrote alone carries no switch, and reads as on:
// the latch must not make the settings unreadable.
func TestAutoMergeSettingReadsOnFromTheEscapeAlone(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	escape := dispatcher.MergeEscape{Repo: "octo/scratch", PR: 341, By: 350, Reason: dispatcher.EscapeReverted, At: noticeAt}
	if _, err := a.RecordEscape(ctx, escape); err != nil {
		t.Fatal(err)
	}
	setting, err := a.Read(ctx)
	if err != nil || !setting.Enabled || setting.Escaped != escape {
		t.Fatalf("Read = %+v, %v, want on with the escape", setting, err)
	}
	if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Get(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestAutoMergeEscapeIsRecordedOnceAndClearedBySwitchingOn(t *testing.T) {
	a, _ := autoMergeSwitchesOver(t)
	ctx := context.Background()
	first := dispatcher.MergeEscape{Repo: "octo/scratch", PR: 341, By: 350, Reason: dispatcher.EscapeReverted, At: noticeAt}
	second := dispatcher.MergeEscape{Repo: "octo/scratch", PR: 344, By: 360, Reason: dispatcher.EscapeFixed, At: noticeAt.Add(time.Hour)}
	if fresh, err := a.RecordEscape(ctx, first); err != nil || !fresh {
		t.Fatalf("RecordEscape = %v, %v, want the first recorded", fresh, err)
	}
	if fresh, err := a.RecordEscape(ctx, second); err != nil || fresh {
		t.Fatalf("RecordEscape = %v, %v, want a later escape to leave the first standing", fresh, err)
	}
	if setting, err := a.Read(ctx); err != nil || setting.Escaped != first {
		t.Fatalf("Read = %+v, %v, want the first escape", setting, err)
	}
	// Switching off leaves the latch: the switch is off, and the escape still
	// holds when it comes back on unacknowledged.
	if err := a.SetEnabled(ctx, false, noticeAt); err != nil {
		t.Fatal(err)
	}
	if setting, _ := a.Read(ctx); setting.Escaped != first {
		t.Fatalf("Read = %+v, want the escape kept while the switch is off", setting)
	}
	if err := a.SetEnabled(ctx, true, noticeAt.Add(2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if setting, err := a.Read(ctx); err != nil || !setting.Enabled || setting.Escaped.PR != 0 {
		t.Fatalf("Read = %+v, %v, want the escape cleared by switching on", setting, err)
	}
}

// A red main's revert can open on a later poll than the latch: the same escape
// seen again names it, while another escape still leaves the latch alone.
func TestALatchedEscapeTakesTheRevertOpenedLater(t *testing.T) {
	a, _ := autoMergeSwitchesOver(t)
	ctx := context.Background()
	red := dispatcher.MergeEscape{Repo: "octo/scratch", PR: 7, Reason: dispatcher.EscapeRedMain, At: noticeAt}
	if fresh, err := a.RecordEscape(ctx, red); err != nil || !fresh {
		t.Fatalf("RecordEscape = %v, %v, want the first recorded", fresh, err)
	}
	named := red
	named.By, named.At = 12, noticeAt.Add(time.Hour)
	if fresh, err := a.RecordEscape(ctx, named); err != nil || fresh {
		t.Fatalf("RecordEscape = %v, %v, want the same escape not counted as a first record", fresh, err)
	}
	for _, other := range []dispatcher.MergeEscape{
		{Repo: "octo/scratch", PR: 7, By: 13, Reason: dispatcher.EscapeReverted},
		{Repo: "octo/scratch", PR: 8, By: 14, Reason: dispatcher.EscapeRedMain},
		{Repo: "octo/other", PR: 7, By: 15, Reason: dispatcher.EscapeRedMain},
		{Repo: "octo/scratch", PR: 7, Reason: dispatcher.EscapeRedMain},
	} {
		if _, err := a.RecordEscape(ctx, other); err != nil {
			t.Fatal(err)
		}
	}
	want := red
	want.By = 12
	if setting, err := a.Read(ctx); err != nil || setting.Escaped != want {
		t.Fatalf("Read = %+v, %v, want %+v", setting.Escaped, err, want)
	}
}

// The owner switching on acknowledges the escaped PR: a poll reads the same revert
// again, and it must not latch a second time, while an escape of another PR still
// does.
func TestAnAcknowledgedEscapeStaysClearedAcrossPolls(t *testing.T) {
	a, _ := autoMergeSwitchesOver(t)
	ctx := context.Background()
	escaped := dispatcher.MergeEscape{Repo: "octo/scratch", PR: 341, By: 350, Reason: dispatcher.EscapeReverted, At: noticeAt}
	if fresh, err := a.RecordEscape(ctx, escaped); err != nil || !fresh {
		t.Fatalf("RecordEscape = %v, %v, want the first recorded", fresh, err)
	}
	if err := a.SetEnabled(ctx, true, noticeAt.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if fresh, err := a.RecordEscape(ctx, escaped); err != nil || fresh {
		t.Fatalf("RecordEscape = %v, %v, want the acknowledged PR to stay cleared", fresh, err)
	}
	if setting, err := a.Read(ctx); err != nil || setting.Escaped.PR != 0 || !setting.Enabled {
		t.Fatalf("Read = %+v, %v, want nothing latched after the re-read", setting, err)
	}
	state, err := a.State(ctx)
	if err != nil || state.Latched || !state.Settled("octo/scratch", 341) || state.Settled("octo/scratch", 342) {
		t.Fatalf("State = %+v, %v, want only PR 341 settled", state, err)
	}
	next := dispatcher.MergeEscape{Repo: "octo/scratch", PR: 342, By: 351, Reason: dispatcher.EscapeFixed, At: noticeAt.Add(2 * time.Hour)}
	if fresh, err := a.RecordEscape(ctx, next); err != nil || !fresh {
		t.Fatalf("RecordEscape = %v, %v, want a new escape to latch again", fresh, err)
	}
}

// Switching on with nothing latched acknowledges nothing, so a first escape
// reported after it still latches.
func TestSwitchingOnWithNothingLatchedClearsNothing(t *testing.T) {
	a, _ := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if err := a.SetEnabled(ctx, true, noticeAt); err != nil {
		t.Fatal(err)
	}
	escaped := dispatcher.MergeEscape{Repo: "octo/scratch", PR: 341, By: 350, Reason: dispatcher.EscapeReverted, At: noticeAt}
	if fresh, err := a.RecordEscape(ctx, escaped); err != nil || !fresh {
		t.Fatalf("RecordEscape = %v, %v, want it to latch", fresh, err)
	}
}

func TestAutoMergeRepositoryChoiceIsOffUntilSavedAndMatchesCaseInsensitively(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	setting, err := a.Read(ctx)
	if err != nil || !setting.Enabled || setting.RepositoryOn("octo/scratch") {
		t.Fatalf("Read = %+v, %v, want the switch on and no repository choice", setting, err)
	}
	if err := a.SetRepositoryEnabled(ctx, "Octo/Scratch", true, noticeAt); err != nil {
		t.Fatal(err)
	}
	snap, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Data(); got[enabledField] != true || !got[setAtField].(time.Time).Equal(noticeAt) {
		t.Fatalf("stored = %v, want the missing document created with the switch on and set_at at %v", got, noticeAt)
	}
	setting, err = a.Read(ctx)
	if err != nil || !setting.RepositoryOn("octo/scratch") || !setting.RepositoryOn("OCTO/SCRATCH") || setting.RepositoryOn("octo/other") {
		t.Fatalf("Read = %+v, %v, want only octo/scratch on, matched without letter case", setting, err)
	}
	if err := a.SetRepositoryEnabled(ctx, "octo/scratch", false, noticeAt); err != nil {
		t.Fatal(err)
	}
	setting, err = a.Read(ctx)
	if err != nil || setting.RepositoryOn("Octo/Scratch") || len(setting.Repositories) != 1 {
		t.Fatalf("Read = %+v, %v, want one saved choice, off", setting, err)
	}
}

func TestAutoMergeRepositoryChoiceLeavesTheSwitchOtherChoicesAndEscapeAlone(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if err := a.SetEnabled(ctx, false, noticeAt); err != nil {
		t.Fatal(err)
	}
	escaped := dispatcher.MergeEscape{Repo: "octo/other", PR: 9, By: 10, Reason: dispatcher.EscapeReverted, At: noticeAt}
	if fresh, err := a.RecordEscape(ctx, escaped); err != nil || !fresh {
		t.Fatalf("RecordEscape = %v, %v, want the latch recorded", fresh, err)
	}
	if err := a.SetRepositoryEnabled(ctx, "octo/scratch", true, noticeAt); err != nil {
		t.Fatal(err)
	}
	if err := a.SetRepositoryEnabled(ctx, "octo/other", false, noticeAt); err != nil {
		t.Fatal(err)
	}
	setting, err := a.Read(ctx)
	if err != nil || setting.Enabled || setting.Escaped != escaped || !setting.RepositoryOn("octo/scratch") || setting.RepositoryOn("octo/other") {
		t.Fatalf("Read = %+v, %v, want the switch off, the latch and both saved choices kept", setting, err)
	}
	snap, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := snap.Data(); got[enabledField] != false || got[escapedPRField] != int64(9) || got[escapedRepoField] != "octo/other" ||
		!got[setAtField].(time.Time).Equal(noticeAt) {
		t.Fatalf("stored = %v, want the switch and the escape latch untouched and set_at at %v", got, noticeAt)
	}
}

func TestAutoMergeSettingRepositoryChoiceLookupIsCaseInsensitiveAndPerRepository(t *testing.T) {
	setting := AutoMergeSetting{Repositories: map[string]bool{
		"octo#scratch": true,
		"octo~other":   false,
	}}
	if !setting.RepositoryOn("Octo/Scratch") {
		t.Fatal("RepositoryOn(Octo/Scratch) = false, want true for the saved octo#scratch choice")
	}
	if setting.RepositoryOn("octo/other") {
		t.Fatal("RepositoryOn(octo/other) = true, want false for its saved off choice")
	}
	if setting.RepositoryOn("octo/missing") {
		t.Fatal("RepositoryOn(octo/missing) = true, want false when no choice was saved")
	}
	if (AutoMergeSetting{Repositories: map[string]bool{"octo/scratch": true}}).RepositoryOn("octo/other") {
		t.Fatal("RepositoryOn(octo/other) = true for a map holding only octo/scratch's on choice, want false")
	}
	if (AutoMergeSetting{}).RepositoryOn("octo/scratch") {
		t.Fatal("RepositoryOn without saved choices = true, want false")
	}
}

func TestAutoMergeSettingReadsNoChoicesWhenTheFieldIsAbsent(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Set(ctx, map[string]any{
		enabledField: true,
	}); err != nil {
		t.Fatal(err)
	}
	setting, err := a.Read(ctx)
	if err != nil || len(setting.Repositories) != 0 || setting.RepositoryOn("octo/scratch") {
		t.Fatalf("Read = %+v, %v, want the switch on with no saved repository choice", setting, err)
	}
}

func TestAutoMergeSettingRefusesARepositoriesFieldThatIsNotAMap(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Set(ctx, map[string]any{
		enabledField:      true,
		repositoriesField: "octo/scratch",
	}); err != nil {
		t.Fatal(err)
	}
	if setting, err := a.Read(ctx); err == nil {
		t.Fatalf("Read = %+v, want an error for a repositories field that is not a map", setting)
	}
}

func TestAutoMergeSettingRefusesARepositoryChoiceThatIsNotABoolean(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Set(ctx, map[string]any{
		enabledField:      true,
		repositoriesField: map[string]any{"octo/scratch": "on"},
	}); err != nil {
		t.Fatal(err)
	}
	if setting, err := a.Read(ctx); err == nil {
		t.Fatalf("Read = %+v, want an error for a choice that is not true or false", setting)
	}
}

func TestSetRepositoryEnabledRefusesACorruptRepositoriesFieldAndStoreFailure(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Set(ctx, map[string]any{
		enabledField:      true,
		repositoriesField: "octo/scratch",
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.SetRepositoryEnabled(ctx, "octo/scratch", true, noticeAt); err == nil {
		t.Fatal("SetRepositoryEnabled succeeded over a repositories field that is not a map")
	}
	if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Set(ctx, map[string]any{enabledField: true}); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := a.SetRepositoryEnabled(cancelled, "octo/scratch", true, noticeAt); err == nil {
		t.Fatal("SetRepositoryEnabled succeeded on a canceled context")
	}
}

func TestDecodeAutoMergeSetting(t *testing.T) {
	empty, err := decodeAutoMergeSetting(map[string]any{})
	if err != nil || !empty.Enabled || len(empty.Repositories) != 0 {
		t.Fatalf("decode empty = %+v, %v, want on with no saved choices", empty, err)
	}
	on, err := decodeAutoMergeSetting(map[string]any{
		enabledField:      true,
		repositoriesField: map[string]any{"Octo/Scratch": true},
	})
	if err != nil || !on.RepositoryOn("octo/scratch") || len(on.Repositories) != 1 {
		t.Fatalf("decode with a choice = %+v, %v, want octo/scratch on", on, err)
	}
	for name, row := range map[string]map[string]any{
		"missing switch beside another field": {setAtField: noticeAt},
		"repositories field not a map":        {enabledField: true, repositoriesField: "octo/scratch"},
		"choice not a boolean":                {enabledField: true, repositoriesField: map[string]any{"octo/scratch": "on"}},
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := decodeAutoMergeSetting(row); err == nil {
				t.Fatalf("decode = %+v, want an error", got)
			}
		})
	}
}

func TestRepositoryChoiceWriteKeepsOtherChoicesAndDropsDuplicateSpellings(t *testing.T) {
	write, err := repositoryChoiceWrite(map[string]any{
		enabledField: false,
		repositoriesField: map[string]any{
			"octo/scratch": false,
			"OCTO~SCRATCH": false,
			"octo/other":   true,
		},
	}, true, "octo/scratch", true, noticeAt)
	if err != nil {
		t.Fatal(err)
	}
	if _, has := write[enabledField]; has {
		t.Fatalf("write = %v, want an existing document's switch untouched", write)
	}
	if !write[setAtField].(time.Time).Equal(noticeAt) {
		t.Fatalf("write set_at = %v, want %v", write[setAtField], noticeAt)
	}
	repositories, ok := write[repositoriesField].(map[string]any)
	if !ok || len(repositories) != 2 {
		t.Fatalf("write repositories = %v, want the other choice and one spelled choice", write[repositoriesField])
	}
	if got := repositories[repositoryChoiceKey("octo/scratch")]; got != true {
		t.Fatalf("scratch choice = %v, want true", got)
	}
	if got := repositories[repositoryChoiceKey("octo/other")]; got != true {
		t.Fatalf("other choice = %v, want true", got)
	}
	created, err := repositoryChoiceWrite(nil, false, "octo/scratch", true, noticeAt)
	if err != nil || created[enabledField] != true {
		t.Fatalf("new document write = %v, %v, want the switch on", created, err)
	}
	if _, err := repositoryChoiceWrite(map[string]any{
		repositoriesField: "octo/scratch",
	}, true, "octo/scratch", true, noticeAt); err == nil {
		t.Fatal("repositoryChoiceWrite accepted a repositories field that is not a map")
	}
}

func TestSetRepositoryEnabledReportsReadAndTransactionFailures(t *testing.T) {
	readErr := errors.New("read denied")
	a := &AutoMergeSwitches{}
	a.snapshot = func(*firestore.Transaction) (map[string]any, bool, error) {
		return nil, false, readErr
	}
	a.runTx = func(ctx context.Context, fn func(context.Context, *firestore.Transaction) error) error {
		return fn(ctx, nil)
	}
	if err := a.SetRepositoryEnabled(context.Background(), "octo/scratch", true, noticeAt); !errors.Is(err, readErr) {
		t.Fatalf("err = %v, want the snapshot read failure", err)
	}
	corrupt := &AutoMergeSwitches{}
	corrupt.snapshot = func(*firestore.Transaction) (map[string]any, bool, error) {
		return map[string]any{repositoriesField: "octo/scratch"}, true, nil
	}
	corrupt.runTx = func(ctx context.Context, fn func(context.Context, *firestore.Transaction) error) error {
		return fn(ctx, nil)
	}
	if err := corrupt.SetRepositoryEnabled(context.Background(), "octo/scratch", true, noticeAt); err == nil {
		t.Fatal("SetRepositoryEnabled accepted a corrupt repositories field")
	}
	txErr := errors.New("transaction failed")
	a = &AutoMergeSwitches{}
	a.snapshot = func(*firestore.Transaction) (map[string]any, bool, error) {
		return nil, false, nil
	}
	a.runTx = func(context.Context, func(context.Context, *firestore.Transaction) error) error {
		return txErr
	}
	if err := a.SetRepositoryEnabled(context.Background(), "octo/scratch", true, noticeAt); !errors.Is(err, txErr) {
		t.Fatalf("err = %v, want the transaction failure", err)
	}
}

func TestSetRepositoryEnabledReplacesBothSpellingsWithOneChoice(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Set(ctx, map[string]any{
		enabledField: true,
		repositoriesField: map[string]any{
			"octo/scratch": true,
			"OCTO~SCRATCH": false,
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := a.SetRepositoryEnabled(ctx, "octo/scratch", true, noticeAt); err != nil {
		t.Fatal(err)
	}
	snap, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fields, ok := snap.Data()[repositoriesField].(map[string]any)
	if !ok || len(fields) != 1 || fields[repositoryChoiceKey("octo/scratch")] != true {
		t.Fatalf("stored repositories = %v, want one canonical choice on", snap.Data()[repositoriesField])
	}
	setting, err := a.Read(ctx)
	if err != nil || !setting.RepositoryOn("Octo/Scratch") {
		t.Fatalf("Read = %+v, %v, want octo/scratch on", setting, err)
	}
}
