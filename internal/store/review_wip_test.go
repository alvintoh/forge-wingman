package store

import (
	"context"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

// reviewWIPOver returns ReviewWIP over the emulator with no document, and
// removes the document afterwards.
func reviewWIPOver(t *testing.T) (*ReviewWIP, *firestore.Client) {
	t.Helper()
	_, client := queue(t)
	doc := client.Collection(settingsCollection).Doc(reviewWIPDocID)
	_, _ = doc.Delete(context.Background())
	t.Cleanup(func() { _, _ = doc.Delete(context.Background()) })
	return NewReviewWIP(client), client
}

func TestReviewWIPIsUnsavedWhileNoDocument(t *testing.T) {
	r, _ := reviewWIPOver(t)
	if n, saved, err := r.Saved(context.Background()); err != nil || saved || n != 0 {
		t.Fatalf("saved = %d, %v, %v, want no saved value", n, saved, err)
	}
}

func TestReviewWIPSetIsReadBackAndRecordsWhen(t *testing.T) {
	r, client := reviewWIPOver(t)
	ctx := context.Background()
	for _, n := range []int{dispatcher.MinReviewWIP, 8, dispatcher.MaxReviewWIP} {
		if err := r.Set(ctx, n, noticeAt); err != nil {
			t.Fatal(err)
		}
		if got, saved, err := r.Saved(ctx); err != nil || !saved || got != n {
			t.Fatalf("saved = %d, %v, %v, want %d", got, saved, err, n)
		}
	}
	snap, err := client.Collection(settingsCollection).Doc(reviewWIPDocID).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	stored := snap.Data()
	if stored[reviewWIPField] != int64(dispatcher.MaxReviewWIP) || !stored[setAtField].(time.Time).Equal(noticeAt) {
		t.Fatalf("stored = %v, want %d set at %v", stored, dispatcher.MaxReviewWIP, noticeAt)
	}
}

func TestReviewWIPRefusesAValueOutsideTheSettingRange(t *testing.T) {
	r, client := reviewWIPOver(t)
	ctx := context.Background()
	for _, n := range []int{0, -1, dispatcher.MaxReviewWIP + 1} {
		if err := r.Set(ctx, n, noticeAt); err == nil {
			t.Fatalf("Set(%d) succeeded, want it refused", n)
		}
	}
	if _, err := client.Collection(settingsCollection).Doc(reviewWIPDocID).Get(ctx); err == nil {
		t.Fatal("a refused Set wrote the document")
	}
}

// TestReviewWIPReportsAFailedRead is the non-NotFound error branch of the
// store's read: a failure other than a missing document is an error, so the
// reader falls back to the environment rather than treating it as unsaved.
func TestReviewWIPReportsAFailedRead(t *testing.T) {
	r, _ := reviewWIPOver(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if n, saved, err := r.Saved(ctx); err == nil {
		t.Fatalf("saved = %d, %v, want an error", n, saved)
	}
}

func TestReviewWIPRefusesAStoredValueItCannotRead(t *testing.T) {
	r, client := reviewWIPOver(t)
	ctx := context.Background()
	write := func(t *testing.T, doc map[string]any) {
		t.Helper()
		if _, err := client.Collection(settingsCollection).Doc(reviewWIPDocID).Set(ctx, doc); err != nil {
			t.Fatal(err)
		}
		if n, saved, err := r.Saved(ctx); err == nil {
			t.Fatalf("Saved = %d, %v, want an error so the reader falls back to the environment", n, saved)
		}
	}
	t.Run("a value that is not a number", func(t *testing.T) {
		write(t, map[string]any{reviewWIPField: "8"})
	})
	t.Run("no value field", func(t *testing.T) {
		write(t, map[string]any{setAtField: noticeAt})
	})
	t.Run("a value of zero", func(t *testing.T) {
		write(t, map[string]any{reviewWIPField: 0})
	})
	t.Run("a value past the range", func(t *testing.T) {
		write(t, map[string]any{reviewWIPField: dispatcher.MaxReviewWIP + 1})
	})
}
