package store

import (
	"context"
	"testing"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

func blockerStarts(t *testing.T) (*BlockerStarts, string) {
	t.Helper()
	_, client := queue(t)
	id := fresh("FRG-546")
	t.Cleanup(func() { _, _ = client.Collection(blockerStartsCollection).Doc(id).Delete(context.Background()) })
	return NewBlockerStarts(client), id
}

func readStart(t *testing.T, s *BlockerStarts, id string) (dispatcher.BlockerStart, bool) {
	t.Helper()
	got, err := s.BlockerStarts(context.Background(), []string{id, "FRG-0-never-started"})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["FRG-0-never-started"]; ok {
		t.Error("a ticket with no record was read as having one")
	}
	start, ok := got[id]
	return start, ok
}

func TestABlockerStartIsBegunConfirmedAndTakenBack(t *testing.T) {
	s, id := blockerStarts(t)
	ctx := context.Background()
	if _, ok := readStart(t, s, id); ok {
		t.Fatal("read a record before any was made")
	}
	if begun, err := s.BeginBlockerStart(ctx, id, ticketFrom, queueAt); err != nil || !begun {
		t.Fatalf("BeginBlockerStart = %v, %v, want it begun", begun, err)
	}
	if got, _ := readStart(t, s, id); !got.From.Equal(ticketFrom) || got.Confirmed || got.Owner {
		t.Errorf("start = %+v, want one begun from %v", got, ticketFrom)
	}
	if err := s.ConfirmBlockerStart(ctx, id, ticketFrom, queueAt); err != nil {
		t.Fatal(err)
	}
	if got, _ := readStart(t, s, id); !got.Confirmed || got.Owner || !got.From.Equal(ticketFrom) {
		t.Errorf("start = %+v, want it confirmed", got)
	}
	if err := s.RecordOwner(ctx, id, queueAt); err != nil {
		t.Fatal(err)
	}
	if got, _ := readStart(t, s, id); !got.Confirmed || !got.Owner {
		t.Errorf("start = %+v, want it taken back", got)
	}
}

func TestABlockerStartIsBegunAgainOnlyWhileItCannotHaveLanded(t *testing.T) {
	ctx := context.Background()
	for name, tt := range map[string]struct {
		then func(*BlockerStarts, string) error
		from time.Time
		want bool
	}{
		"never confirmed, the ticket unchanged": {nil, ticketFrom, true},
		"never confirmed, the ticket changed":   {nil, ticketFrom.Add(time.Millisecond), false},
		"confirmed":                             {func(s *BlockerStarts, id string) error { return s.ConfirmBlockerStart(ctx, id, ticketFrom, queueAt) }, ticketFrom, false},
		"taken back":                            {func(s *BlockerStarts, id string) error { return s.RecordOwner(ctx, id, queueAt) }, ticketFrom, false},
		"dropped":                               {func(s *BlockerStarts, id string) error { return s.DropBlockerStart(ctx, id, queueAt) }, ticketFrom.Add(time.Hour), true},
	} {
		t.Run(name, func(t *testing.T) {
			s, id := blockerStarts(t)
			if _, err := s.BeginBlockerStart(ctx, id, ticketFrom, queueAt); err != nil {
				t.Fatal(err)
			}
			if tt.then != nil {
				if err := tt.then(s, id); err != nil {
					t.Fatal(err)
				}
			}
			if begun, err := s.BeginBlockerStart(ctx, id, tt.from, queueAt.Add(time.Minute)); err != nil || begun != tt.want {
				t.Errorf("BeginBlockerStart = %v, %v, want %v", begun, err, tt.want)
			}
		})
	}
}

func TestAnOwnersHandOverIsRecordedWithNoStart(t *testing.T) {
	s, id := blockerStarts(t)
	ctx := context.Background()
	if err := s.RecordOwner(ctx, id, queueAt); err != nil {
		t.Fatal(err)
	}
	if got, ok := readStart(t, s, id); !ok || !got.Owner || got.Confirmed {
		t.Errorf("start = %+v, want the owner's", got)
	}
	if begun, err := s.BeginBlockerStart(ctx, id, ticketFrom, queueAt); err != nil || begun {
		t.Errorf("BeginBlockerStart = %v, %v, want the owner's ticket left alone", begun, err)
	}
}

// TestADropKeepsWhatAnotherPollRecorded: two polls may begin one hand-over from the
// same read, and the one Linear refused must not erase the other's.
func TestADropKeepsWhatAnotherPollRecorded(t *testing.T) {
	ctx := context.Background()
	later := queueAt.Add(time.Second)
	for name, tt := range map[string]struct {
		then func(*BlockerStarts, string) error
		kept bool
	}{
		"its own, unconfirmed": {func(*BlockerStarts, string) error { return nil }, false},
		"dropped already":      {func(s *BlockerStarts, id string) error { return s.DropBlockerStart(ctx, id, later) }, false},
		"begun by another poll": {func(s *BlockerStarts, id string) error {
			_, err := s.BeginBlockerStart(ctx, id, ticketFrom, later.Add(time.Second))
			return err
		}, true},
		"confirmed since":   {func(s *BlockerStarts, id string) error { return s.ConfirmBlockerStart(ctx, id, ticketFrom, later) }, true},
		"the owner's since": {func(s *BlockerStarts, id string) error { return s.RecordOwner(ctx, id, later) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			s, id := blockerStarts(t)
			// Finer than the store keeps, as a real clock reads.
			begun := later.Add(1500 * time.Nanosecond)
			if name == "dropped already" {
				begun = later
			}
			if _, err := s.BeginBlockerStart(ctx, id, ticketFrom, begun); err != nil {
				t.Fatal(err)
			}
			if err := tt.then(s, id); err != nil {
				t.Fatal(err)
			}
			if err := s.DropBlockerStart(ctx, id, begun); err != nil {
				t.Fatal(err)
			}
			if _, kept := readStart(t, s, id); kept != tt.kept {
				t.Errorf("kept = %v, want %v", kept, tt.kept)
			}
		})
	}
}

func TestAConfirmedStartIsKeptAfterAnotherPollDroppedIt(t *testing.T) {
	s, id := blockerStarts(t)
	ctx := context.Background()
	if err := s.ConfirmBlockerStart(ctx, id, ticketFrom, queueAt); err != nil {
		t.Fatal(err)
	}
	if got, _ := readStart(t, s, id); !got.Confirmed || !got.From.Equal(ticketFrom) {
		t.Errorf("start = %+v, want it confirmed from %v", got, ticketFrom)
	}
}
