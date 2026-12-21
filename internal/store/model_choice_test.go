package store

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// modelChoiceOver returns ModelChoice over the emulator with no document, and
// removes the document afterwards.
func modelChoiceOver(t *testing.T) (*ModelChoice, *firestore.Client) {
	t.Helper()
	_, client := queue(t)
	doc := client.Collection(settingsCollection).Doc(modelChoiceDocID)
	_, _ = doc.Delete(context.Background())
	t.Cleanup(func() { _, _ = doc.Delete(context.Background()) })
	return NewModelChoice(client), client
}

func TestModelChoiceReadsAsDefaultsWhileNoneIsSaved(t *testing.T) {
	m, _ := modelChoiceOver(t)
	ctx := context.Background()
	if saved, invalid, err := m.Saved(ctx); err != nil || saved != (runner.ModelChoice{}) || len(invalid) != 0 {
		t.Fatalf("saved = %+v %v, %v, want none", saved, invalid, err)
	}
	got, _, err := m.Value(ctx)
	want := runner.ModelChoice{Plan: "opencode-go/deepseek-v4.1-flash", Build: "opencode-go/deepseek-v4.1-flash", Review: "opencode-go/muse-ember-1.1"}
	if err != nil || got != want {
		t.Fatalf("value = %+v, %v, want %+v", got, err, want)
	}
}

func TestModelChoiceWriteHoldsTheTimeAndOnlyThePostedPhases(t *testing.T) {
	got := modelChoiceWrite(map[runner.Phase]string{runner.PhaseBuild: "b", runner.PhaseReview: "r"}, noticeAt)
	want := map[string]any{setAtField: noticeAt, "build": "b", "review": "r"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("write = %v, want %v", got, want)
	}
}

func TestModelChoiceSetKeepsTheOtherPhasesAndRecordsWhen(t *testing.T) {
	m, client := modelChoiceOver(t)
	ctx := context.Background()
	if err := m.Set(ctx, map[runner.Phase]string{runner.PhaseBuild: "opencode-go/claude-haiku-5-5"}, noticeAt); err != nil {
		t.Fatal(err)
	}
	if err := m.Set(ctx, map[runner.Phase]string{runner.PhaseReview: "opencode-go/muse-ember-1.1"}, noticeAt); err != nil {
		t.Fatal(err)
	}
	saved, _, err := m.Saved(ctx)
	if want := (runner.ModelChoice{Build: "opencode-go/claude-haiku-5-5", Review: "opencode-go/muse-ember-1.1"}); err != nil || saved != want {
		t.Fatalf("saved = %+v, %v, want %+v", saved, err, want)
	}
	snap, err := client.Collection(settingsCollection).Doc(modelChoiceDocID).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !snap.Data()[setAtField].(time.Time).Equal(noticeAt) {
		t.Fatalf("stored = %v, want set at %v", snap.Data(), noticeAt)
	}
}

func TestModelChoiceSetRefusesAChoiceThatIsNotValidAndSavesNothing(t *testing.T) {
	m, client := modelChoiceOver(t)
	ctx := context.Background()
	for name, tc := range map[string]struct {
		phase runner.Phase
		model string
	}{
		"unknown model":       {runner.PhasePlan, "opencode-go/nope"},
		"unknown phase":       {runner.PhaseFix, "opencode-go/claude-haiku-5-5"},
		"build is the review": {runner.PhaseBuild, "opencode-go/muse-ember-1.1"},
	} {
		if err := m.Set(ctx, map[runner.Phase]string{tc.phase: tc.model}, noticeAt); !errors.Is(err, runner.ErrModelChoice) {
			t.Errorf("%s: err = %v, want ErrModelChoice", name, err)
		}
	}
	if _, err := client.Collection(settingsCollection).Doc(modelChoiceDocID).Get(ctx); err == nil {
		t.Fatal("a refused Set wrote the document")
	}
}

func TestModelChoiceReadKeepsTheValidPhasesBesideAStaleOne(t *testing.T) {
	m, client := modelChoiceOver(t)
	ctx := context.Background()
	doc := client.Collection(settingsCollection).Doc(modelChoiceDocID)
	if _, err := doc.Set(ctx, map[string]any{"plan": "opencode-go/retired", "build": "opencode-go/claude-haiku-5-5"}); err != nil {
		t.Fatal(err)
	}
	saved, invalid, err := m.Saved(ctx)
	if err != nil || saved != (runner.ModelChoice{Build: "opencode-go/claude-haiku-5-5"}) || !slices.Equal(invalid, []runner.Phase{runner.PhasePlan}) {
		t.Fatalf("Saved = %+v %v, %v", saved, invalid, err)
	}
	value, invalid, err := m.Value(ctx)
	if err != nil || value.Plan != "opencode-go/retired" || value.Build != "opencode-go/claude-haiku-5-5" || len(invalid) != 1 {
		t.Fatalf("Value = %+v %v, %v, want the stale plan shown", value, invalid, err)
	}
	// An unrelated stale phase does not block a save, and the save keeps the stale one for the owner to fix.
	if err := m.Set(ctx, map[runner.Phase]string{runner.PhaseReview: "opencode-go/claude-haiku-5-5"}, noticeAt); !errors.Is(err, runner.ErrModelChoice) {
		t.Fatalf("review equal to the valid build: err = %v, want ErrModelChoice", err)
	}
	if err := m.Set(ctx, map[runner.Phase]string{runner.PhaseReview: "opencode-go/muse-ember-1.1"}, noticeAt); err != nil {
		t.Fatalf("Set beside a stale plan: %v", err)
	}
	if err := m.Set(ctx, map[runner.Phase]string{runner.PhasePlan: "opencode-go/deepseek-v4.1-flash"}, noticeAt); err != nil {
		t.Fatalf("Set over the stale plan: %v", err)
	}
}

func TestModelChoiceSetSwapsBuildAndReviewAtomicallyAndRefusesTheWholeCombination(t *testing.T) {
	m, _ := modelChoiceOver(t)
	ctx := context.Background()
	const haiku, muse = "opencode-go/claude-haiku-5-5", "opencode-go/muse-ember-1.1"
	if err := m.Set(ctx, map[runner.Phase]string{runner.PhaseBuild: haiku, runner.PhaseReview: muse}, noticeAt); err != nil {
		t.Fatal(err)
	}
	if err := m.Set(ctx, map[runner.Phase]string{runner.PhaseBuild: muse, runner.PhaseReview: haiku}, noticeAt); err != nil {
		t.Fatalf("swap: %v", err)
	}
	err := m.Set(ctx, map[runner.Phase]string{runner.PhasePlan: haiku, runner.PhaseReview: muse}, noticeAt)
	if !errors.Is(err, runner.ErrModelChoice) {
		t.Fatalf("review equal to build: err = %v, want ErrModelChoice", err)
	}
	saved, _, _ := m.Saved(ctx)
	if saved != (runner.ModelChoice{Build: muse, Review: haiku}) {
		t.Fatalf("saved = %+v after a refusal", saved)
	}
}

func TestModelChoiceConcurrentSavesNeverLeaveBuildEqualToReview(t *testing.T) {
	m, _ := modelChoiceOver(t)
	ctx := context.Background()
	const a = "opencode-go/claude-haiku-5-5"
	var wg sync.WaitGroup
	for _, phase := range []runner.Phase{runner.PhaseBuild, runner.PhaseReview} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = m.Set(ctx, map[runner.Phase]string{phase: a}, noticeAt)
		}()
	}
	wg.Wait()
	if _, invalid, err := m.Saved(ctx); err != nil || len(invalid) != 0 {
		t.Fatalf("after concurrent saves: invalid = %v, %v", invalid, err)
	}
}

func TestReadModelChoiceSeparatesValidFromInvalidPhases(t *testing.T) {
	stored, valid, invalid := readModelChoice(map[string]any{
		"plan": int64(3), "build": "opencode-go/retired", "review": "opencode-go/claude-haiku-5-5",
	})
	if stored != (runner.ModelChoice{Build: "opencode-go/retired", Review: "opencode-go/claude-haiku-5-5"}) {
		t.Errorf("stored = %+v", stored)
	}
	if valid != (runner.ModelChoice{Review: "opencode-go/claude-haiku-5-5"}) {
		t.Errorf("valid = %+v", valid)
	}
	if !slices.Equal(invalid, []runner.Phase{runner.PhasePlan, runner.PhaseBuild}) {
		t.Errorf("invalid = %v, want plan then build", invalid)
	}
	if _, _, invalid := readModelChoice(nil); len(invalid) != 0 {
		t.Errorf("no document: invalid = %v, want none", invalid)
	}
}
