package store

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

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

// storeAutoMergeDocument stores fields as the whole auto-merge document.
func storeAutoMergeDocument(t *testing.T, client *firestore.Client, fields map[string]any) {
	t.Helper()
	if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Set(context.Background(), fields); err != nil {
		t.Fatal(err)
	}
}

// storedAutoMergeDocument reads the auto-merge document's fields as stored.
func storedAutoMergeDocument(t *testing.T, client *firestore.Client) map[string]any {
	t.Helper()
	snap, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snap.Data()
}

func TestARepositorysChoiceIsOffUntilSaved(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	setting, err := a.Read(ctx)
	if err != nil || !setting.Enabled || setting.RepositoryOn("octo/my.scratch") {
		t.Fatalf("Read = %+v, %v, want the switch on and no repository on", setting, err)
	}
	if err := a.SetRepositoryEnabled(ctx, "Octo/My.Scratch", true); err != nil {
		t.Fatal(err)
	}
	// The missing document is created with the switch on, or it would read as an error.
	want := map[string]any{enabledField: true, repositoriesField: map[string]any{"octo/my.scratch": true}}
	if got := storedAutoMergeDocument(t, client); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored = %v, want %v", got, want)
	}
	setting, err = a.Read(ctx)
	if err != nil || !setting.RepositoryOn("octo/my.scratch") || !setting.RepositoryOn("OCTO/MY.SCRATCH") || setting.RepositoryOn("octo/other") {
		t.Fatalf("Read = %+v, %v, want that repository alone on, in any letter case", setting, err)
	}
	if err := a.SetRepositoryEnabled(ctx, "octo/my.scratch", false); err != nil {
		t.Fatal(err)
	}
	if setting, err = a.Read(ctx); err != nil || setting.RepositoryOn("octo/my.scratch") {
		t.Fatalf("Read = %+v, %v, want the choice off", setting, err)
	}
}

func TestSettingARepositorysChoiceChangesNothingElse(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if err := a.SetEnabled(ctx, false, noticeAt); err != nil {
		t.Fatal(err)
	}
	if fresh, err := a.RecordEscape(ctx, dispatcher.MergeEscape{Repo: "octo/other", PR: 9, By: 10, Reason: dispatcher.EscapeReverted, At: noticeAt}); err != nil || !fresh {
		t.Fatalf("RecordEscape = %v, %v, want the latch recorded", fresh, err)
	}
	if err := a.SetRepositoryEnabled(ctx, "octo/other", true); err != nil {
		t.Fatal(err)
	}
	want := storedAutoMergeDocument(t, client)
	if want[enabledField] != false {
		t.Fatalf("stored = %v, want the first choice to leave the switch off", want)
	}
	if err := a.SetRepositoryEnabled(ctx, "octo/scratch", true); err != nil {
		t.Fatal(err)
	}
	want[repositoriesField] = map[string]any{"octo/other": true, "octo/scratch": true}
	if got := storedAutoMergeDocument(t, client); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored = %v, want %v: the switch, when it was set, the latch and the other choice as they were", got, want)
	}
}

// Switching everything off and on again returns each repository to its own choice.
func TestTheSwitchLeavesEveryRepositorysChoice(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	choices := map[string]any{"octo/scratch": true, "octo/other": false}
	storeAutoMergeDocument(t, client, map[string]any{enabledField: true, repositoriesField: choices})
	for _, on := range []bool{false, true} {
		if err := a.SetEnabled(ctx, on, noticeAt); err != nil {
			t.Fatal(err)
		}
		if got := storedAutoMergeDocument(t, client); got[enabledField] != on || !reflect.DeepEqual(got[repositoriesField], choices) {
			t.Fatalf("stored = %v, want the switch %v and the choices %v", got, on, choices)
		}
	}
}

func TestSetRepositoryEnabledRefusesANameThatIsNotARepository(t *testing.T) {
	a := NewAutoMergeSwitches(nil)
	for _, name := range []string{"", "octo", "octo/scratch/x"} {
		if err := a.SetRepositoryEnabled(context.Background(), name, true); err == nil {
			t.Errorf("SetRepositoryEnabled(%q) succeeded, want it refused", name)
		}
	}
}

func TestSetRepositoryEnabledReportsAStoreFailure(t *testing.T) {
	a, _ := autoMergeSwitchesOver(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.SetRepositoryEnabled(ctx, "octo/scratch", true); err == nil {
		t.Fatal("SetRepositoryEnabled succeeded on a cancelled context")
	}
	if _, err := a.Read(ctx); err == nil || errors.Is(err, ErrAutoMergeMalformed) {
		t.Fatalf("Read = %v, want a failed read not called malformed", err)
	}
}

// A document whose choices cannot be trusted reads as an error, and setting the
// repository's choice again repairs it.
func TestSettingAChoiceRepairsADocumentThatReadsAsAnError(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	for name, choices := range map[string]any{
		"two spellings of one repository": map[string]any{"Octo/Scratch": true, "octo/scratch": true, "octo/other": true},
		"a choice that is not a boolean":  map[string]any{"octo/scratch": "on", "octo/other": true},
		"choices that are not a map":      "octo/scratch",
	} {
		t.Run(name, func(t *testing.T) {
			storeAutoMergeDocument(t, client, map[string]any{enabledField: true, repositoriesField: choices})
			if setting, err := a.Read(ctx); !errors.Is(err, ErrAutoMergeMalformed) {
				t.Fatalf("Read = %+v, %v, want the document named malformed", setting, err)
			}
			if err := a.SetRepositoryEnabled(ctx, "octo/scratch", false); err != nil {
				t.Fatal(err)
			}
			setting, err := a.Read(ctx)
			if err != nil || setting.RepositoryOn("octo/scratch") {
				t.Fatalf("Read = %+v, %v, want the repository off", setting, err)
			}
		})
	}
}

func TestSettingAChoiceOnAnEmptyDocumentLeavesItReadable(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	storeAutoMergeDocument(t, client, map[string]any{})
	if err := a.SetRepositoryEnabled(context.Background(), "octo/scratch", true); err != nil {
		t.Fatal(err)
	}
	if setting, err := a.Read(context.Background()); err != nil || !setting.Enabled || !setting.RepositoryOn("octo/scratch") {
		t.Fatalf("Read = %+v, %v, want the switch and the repository on", setting, err)
	}
}

func TestDecodeAutoMergeSetting(t *testing.T) {
	for name, tt := range map[string]struct {
		row     map[string]any
		on      bool
		wantErr bool
	}{
		"an empty document":                  {map[string]any{}, false, false},
		"a document from before the choices": {map[string]any{enabledField: true, setAtField: noticeAt}, false, false},
		"a choice in another letter case":    {map[string]any{enabledField: true, repositoriesField: map[string]any{"Octo/Scratch": true}}, true, false},
		"another repository's choice":        {map[string]any{enabledField: true, repositoriesField: map[string]any{"octo/other": true}}, false, false},
		"a choice without the switch":        {map[string]any{repositoriesField: map[string]any{"octo/scratch": true}}, false, true},
		"choices that are not a map":         {map[string]any{enabledField: true, repositoriesField: "octo/scratch"}, false, true},
		"choices that are null":              {map[string]any{enabledField: true, repositoriesField: nil}, false, true},
		"a choice that is not a boolean":     {map[string]any{enabledField: true, repositoriesField: map[string]any{"octo/scratch": "on"}}, false, true},
		"two spellings of one repository":    {map[string]any{enabledField: true, repositoriesField: map[string]any{"octo/scratch": true, "OCTO/scratch": true}}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := decodeAutoMergeSetting(tt.row)
			if (err != nil) != tt.wantErr || got.RepositoryOn("octo/scratch") != tt.on {
				t.Fatalf("decode = %+v, %v, want on %v, error %v", got, err, tt.on, tt.wantErr)
			}
		})
	}
}

func TestABlankRepositoryIsNeverOn(t *testing.T) {
	if (AutoMergeSetting{Repositories: map[string]bool{"": true}}).RepositoryOn("") {
		t.Fatal(`RepositoryOn("") = true, want a run with no repository held`)
	}
}

func TestAutoMergeAllowedTakesTheSwitchTheChoiceAndNoEscape(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	allowed := func() (scratch, other bool) {
		t.Helper()
		allows, err := a.AutoMergeAllowed(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return allows("Octo/Scratch"), allows("octo/other")
	}
	if err := a.SetRepositoryEnabled(ctx, "octo/scratch", true); err != nil {
		t.Fatal(err)
	}
	if scratch, other := allowed(); !scratch || other {
		t.Errorf("allowed = %v, %v, want only the repository switched on", scratch, other)
	}
	if _, err := a.RecordEscape(ctx, dispatcher.MergeEscape{Repo: "octo/other", PR: 3, Reason: "reverted", At: noticeAt}); err != nil {
		t.Fatal(err)
	}
	if scratch, _ := allowed(); scratch {
		t.Error("allowed while an escape is latched")
	}
	if err := a.SetEnabled(ctx, true, noticeAt); err != nil {
		t.Fatal(err)
	}
	if scratch, _ := allowed(); !scratch {
		t.Error("not allowed once the escape is cleared")
	}
	if err := a.SetEnabled(ctx, false, noticeAt); err != nil {
		t.Fatal(err)
	}
	if scratch, _ := allowed(); scratch {
		t.Error("allowed with the switch off")
	}
	if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Set(ctx, map[string]any{enabledField: "yes"}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.AutoMergeAllowed(ctx); err == nil {
		t.Error("a malformed document was read")
	}
}

func TestAnyRepositoryOn(t *testing.T) {
	for name, tt := range map[string]struct {
		choices map[string]bool
		want    bool
	}{
		"none saved":    {nil, false},
		"all off":       {map[string]bool{"octo/scratch": false}, false},
		"one on of two": {map[string]bool{"octo/scratch": false, "octo/other": true}, true},
	} {
		if got := (AutoMergeSetting{Repositories: tt.choices}).AnyRepositoryOn(); got != tt.want {
			t.Errorf("%s: AnyRepositoryOn = %v, want %v", name, got, tt.want)
		}
	}
}

func TestAFrontEndChoiceIsOffUntilSaved(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	setting, err := a.Read(ctx)
	if err != nil || setting.FrontEndOn("octo/scratch") {
		t.Fatalf("Read = %+v, %v, want no repository on", setting, err)
	}
	if err := a.SetRepositoryFrontEndEnabled(ctx, "Octo/Scratch", true); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{enabledField: true, frontEndChoicesField: map[string]any{"octo/scratch": true}}
	if got := storedAutoMergeDocument(t, client); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored = %v, want %v", got, want)
	}
	setting, err = a.Read(ctx)
	if err != nil || !setting.FrontEndOn("octo/scratch") || !setting.FrontEndOn("OCTO/SCRATCH") || setting.FrontEndOn("octo/other") {
		t.Fatalf("Read = %+v, %v, want that repository alone on", setting, err)
	}
	if err := a.SetRepositoryFrontEndEnabled(ctx, "octo/scratch", false); err != nil {
		t.Fatal(err)
	}
	if setting, err = a.Read(ctx); err != nil || setting.FrontEndOn("octo/scratch") {
		t.Fatalf("Read = %+v, %v, want the choice off", setting, err)
	}
}

func TestSetRepositoryFrontEndEnabledRefusesANameThatIsNotARepository(t *testing.T) {
	a := NewAutoMergeSwitches(nil)
	for _, name := range []string{"", "octo", "octo/scratch/x"} {
		if err := a.SetRepositoryFrontEndEnabled(context.Background(), name, true); err == nil {
			t.Errorf("SetRepositoryFrontEndEnabled(%q) succeeded, want it refused", name)
		}
	}
}

func TestSetRepositoryFrontEndEnabledReportsAStoreFailure(t *testing.T) {
	a, _ := autoMergeSwitchesOver(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.SetRepositoryFrontEndEnabled(ctx, "octo/scratch", true); err == nil {
		t.Fatal("SetRepositoryFrontEndEnabled succeeded on a cancelled context")
	}
}

func TestSeedingFrontEndChoicesStoresTheDefaultsOnce(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if err := a.SeedFrontEndChoices(ctx, []string{"Octo/Scratch", "octo/other", "bad"}, `{"octo/scratch":["web/"]}`); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{
		enabledField:         true,
		frontEndSeededField:  true,
		frontEndChoicesField: map[string]any{"octo/scratch": false, "octo/other": true},
	}
	if got := storedAutoMergeDocument(t, client); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored = %v, want %v", got, want)
	}
	if err := a.SeedFrontEndChoices(ctx, []string{"octo/third"}, ""); err != nil {
		t.Fatal(err)
	}
	if got := storedAutoMergeDocument(t, client); !reflect.DeepEqual(got, want) {
		t.Fatalf("stored = %v, want the seed left as it was", got)
	}
	setting, err := a.Read(ctx)
	if err != nil || setting.FrontEndOn("octo/third") || setting.FrontEndOn("octo/scratch") || !setting.FrontEndOn("octo/other") {
		t.Fatalf("Read = %+v, %v, want the seeded choices and a new repository off", setting, err)
	}
}

func TestSeedingFrontEndChoicesKeepsASavedChoice(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if err := a.SetRepositoryFrontEndEnabled(ctx, "octo/scratch", true); err != nil {
		t.Fatal(err)
	}
	if err := a.SeedFrontEndChoices(ctx, []string{"octo/scratch", "octo/other"}, `{"octo/other":["web/"]}`); err != nil {
		t.Fatal(err)
	}
	setting, err := a.Read(ctx)
	if err != nil || !setting.FrontEndOn("octo/scratch") || setting.FrontEndOn("octo/other") || !setting.FrontEndSeeded {
		t.Fatalf("Read = %+v, %v, want the saved choice kept and the other seeded off", setting, err)
	}
	if got, want := storedAutoMergeDocument(t, client)[frontEndChoicesField], map[string]any{"octo/scratch": true, "octo/other": false}; !reflect.DeepEqual(got, want) {
		t.Fatalf("front_end = %v, want %v", got, want)
	}
}

func TestSeedingFrontEndChoicesLeavesMalformedPathsUntilTheyAreFixed(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	ctx := context.Background()
	if err := a.SeedFrontEndChoices(ctx, []string{"octo/scratch", "octo/other"}, "web/"); err == nil {
		t.Fatal("SeedFrontEndChoices succeeded with unreadable paths")
	}
	setting, err := a.Read(ctx)
	if err != nil || setting.FrontEndSeeded || setting.FrontEndOn("octo/scratch") || setting.FrontEndOn("octo/other") {
		t.Fatalf("Read = %+v, %v, want nothing seeded and both off", setting, err)
	}
	if _, err := client.Collection(settingsCollection).Doc(autoMergeSwitchDocID).Get(ctx); status.Code(err) != codes.NotFound {
		t.Fatalf("document after unreadable paths: err = %v, want nothing stored", err)
	}
	if err := a.SeedFrontEndChoices(ctx, []string{"octo/scratch", "octo/other"}, `{"octo/scratch":["web/"]}`); err != nil {
		t.Fatal(err)
	}
	setting, err = a.Read(ctx)
	if err != nil || !setting.FrontEndSeeded || setting.FrontEndOn("octo/scratch") || !setting.FrontEndOn("octo/other") {
		t.Fatalf("Read = %+v, %v, want the later fixed paths seeded", setting, err)
	}
}

func TestSeedingFrontEndChoicesReportsAStoreFailure(t *testing.T) {
	a, _ := autoMergeSwitchesOver(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := a.SeedFrontEndChoices(ctx, []string{"octo/scratch"}, ""); err == nil {
		t.Fatal("SeedFrontEndChoices succeeded on a cancelled context")
	}
}

func TestFrontEndChoiceOnRejectsANameThatIsNotARepository(t *testing.T) {
	if (AutoMergeSetting{}).FrontEndChoiceOn("bad", "") {
		t.Fatal("FrontEndChoiceOn accepted a name that is not owner/name")
	}
}

func TestFrontEndTransactionHelpersReturnSnapshotErrors(t *testing.T) {
	boom := errors.New("snapshot failed")
	read := func(*firestore.Transaction) (map[string]any, bool, error) {
		return nil, false, boom
	}
	a := NewAutoMergeSwitches(nil)
	if err := a.writeRepositoryChoice(nil, "octo/scratch", true, frontEndChoicesField, read); !errors.Is(err, boom) {
		t.Fatalf("writeRepositoryChoice err = %v, want the snapshot error", err)
	}
	if err := a.seedFrontEndChoices(nil, []string{"octo/scratch"}, map[string]bool{}, read); !errors.Is(err, boom) {
		t.Fatalf("seedFrontEndChoices err = %v, want the snapshot error", err)
	}
}

func TestSeedingFrontEndChoicesReportsAMalformedStoredChoice(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	storeAutoMergeDocument(t, client, map[string]any{
		enabledField:         true,
		frontEndChoicesField: map[string]any{"octo/scratch": "on"},
	})
	if err := a.SeedFrontEndChoices(context.Background(), []string{"octo/scratch"}, ""); err == nil {
		t.Fatal("SeedFrontEndChoices succeeded over a malformed stored choice")
	}
}

func TestFrontEndChoiceOnUsesTheUnseededDefault(t *testing.T) {
	unseeded := AutoMergeSetting{}
	if unseeded.FrontEndChoiceOn("octo/scratch", `{"octo/scratch":["web/"]}`) {
		t.Fatal("an unseeded named repository should wait")
	}
	if !unseeded.FrontEndChoiceOn("octo/other", `{"octo/scratch":["web/"]}`) {
		t.Fatal("an unseeded listed repository not named should start on")
	}
	if unseeded.FrontEndChoiceOn("octo/other", "not json") {
		t.Fatal("unreadable paths should fall back off")
	}
	seeded := AutoMergeSetting{FrontEndSeeded: true}
	if seeded.FrontEndChoiceOn("octo/other", "") {
		t.Fatal("a seeded repository with no saved choice should wait")
	}
	savedOff := AutoMergeSetting{FrontEnd: map[string]bool{"octo/other": false}}
	if savedOff.FrontEndChoiceOn("octo/other", "") {
		t.Fatal("a saved off choice should wait")
	}
}

func TestAFrontEndChoiceThatCannotBeReadIsMalformed(t *testing.T) {
	a, client := autoMergeSwitchesOver(t)
	for name, row := range map[string]map[string]any{
		"a choice that is not a boolean": {
			enabledField:         true,
			frontEndChoicesField: map[string]any{"octo/scratch": "on"},
		},
		"choices that are not a map": {
			enabledField:         true,
			frontEndChoicesField: "octo/scratch",
		},
		"a seeded flag that is not a boolean": {
			enabledField:        true,
			frontEndSeededField: "yes",
		},
	} {
		t.Run(name, func(t *testing.T) {
			storeAutoMergeDocument(t, client, row)
			if setting, err := a.Read(context.Background()); !errors.Is(err, ErrAutoMergeMalformed) {
				t.Fatalf("Read = %+v, %v, want the document named malformed", setting, err)
			}
		})
	}
}
