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
			if begun, err := s.BeginBlockerStart(ctx, id, tt.from, queueAt.Add(startRetryAfter+time.Second)); err != nil || begun != tt.want {
				t.Errorf("BeginBlockerStart = %v, %v, want %v", begun, err, tt.want)
			}
		})
	}
}

// TestABlockerStartUnderWayIsAnotherPollsToSettle: a begin within the minute one
// poll may spend on it is refused, and the next scheduled poll's is not.
func TestABlockerStartIsBegunAgainFromATimeFinerThanTheStoreKeeps(t *testing.T) {
	s, id := blockerStarts(t)
	ctx, from := context.Background(), ticketFrom.Add(500*time.Nanosecond)
	for i, at := range []time.Time{queueAt, queueAt.Add(time.Hour)} {
		if begun, err := s.BeginBlockerStart(ctx, id, from, at); err != nil || !begun {
			t.Fatalf("begin %d = %v, %v, want it begun: the ticket is unchanged", i+1, begun, err)
		}
	}
}

func TestABlockerStartUnderWayIsAnotherPollsToSettle(t *testing.T) {
	ctx := context.Background()
	for after, want := range map[time.Duration]bool{-time.Second: false, 0: false, startRetryAfter: false, startRetryAfter + time.Millisecond: true, 10 * time.Minute: true} {
		t.Run(after.String(), func(t *testing.T) {
			s, id := blockerStarts(t)
			if _, err := s.BeginBlockerStart(ctx, id, ticketFrom, queueAt); err != nil {
				t.Fatal(err)
			}
			if begun, err := s.BeginBlockerStart(ctx, id, ticketFrom, queueAt.Add(after)); err != nil || begun != want {
				t.Errorf("BeginBlockerStart = %v, %v, want %v", begun, err, want)
			}
		})
	}
}

func TestAnOwnersTicketIsToldOnceUntilItIsTheirsAgain(t *testing.T) {
	s, id := blockerStarts(t)
	ctx := context.Background()
	for i, step := range []struct {
		do   func(context.Context, string, time.Time) error
		want bool
	}{{s.RecordOwner, false}, {s.RecordTold, true}, {s.RecordOwner, false}} {
		if err := step.do(ctx, id, queueAt.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
		if got, _ := readStart(t, s, id); got.Told != step.want || !got.Owner {
			t.Errorf("after step %d start = %+v, want told %v", i, got, step.want)
		}
	}
}

func TestAStartReadsBackWhenItWasBegunAndConfirmed(t *testing.T) {
	s, id := blockerStarts(t)
	ctx := context.Background()
	if _, err := s.BeginBlockerStart(ctx, id, ticketFrom, queueAt); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmBlockerStart(ctx, id, ticketFrom, queueAt.Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if got, _ := readStart(t, s, id); !got.BegunAt.Equal(queueAt) || !got.ConfirmedAt.Equal(queueAt.Add(time.Second)) {
		t.Errorf("start = %+v, want both times", got)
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
			_, err := s.BeginBlockerStart(ctx, id, ticketFrom, later.Add(2*startRetryAfter))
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
