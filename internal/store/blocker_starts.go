package store

import (
	"context"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

const (
	blockerStartsCollection = "blocker_starts"
	startFromField          = "ticket_updated_at"
	startConfirmedAtField   = "confirmed_at"
	startOwnerAtField       = "owner_at"
	startToldAtField        = "told_at"
)

// startRetryAfter is how long a begun hand-over is another poll's to settle: longer
// than one poll spends on it.
const startRetryAfter = time.Minute

// blockerStartDoc is who handed one ticket over. It is kept once the ticket closes, so
// one reopened is not handed over again.
type blockerStartDoc struct {
	From        time.Time `firestore:"ticket_updated_at"`
	BegunAt     time.Time `firestore:"begun_at"`
	ConfirmedAt time.Time `firestore:"confirmed_at,omitempty"`
	OwnerAt     time.Time `firestore:"owner_at,omitempty"`
	ToldAt      time.Time `firestore:"told_at,omitempty"`
}

func (d blockerStartDoc) start() dispatcher.BlockerStart {
	return dispatcher.BlockerStart{
		Owner: !d.OwnerAt.IsZero(), From: d.From, BegunAt: d.BegunAt,
		Confirmed: !d.ConfirmedAt.IsZero(), ConfirmedAt: d.ConfirmedAt,
		Told: !d.ToldAt.IsZero() && !d.ToldAt.Before(d.OwnerAt),
	}
}

// BlockerStarts keeps one blocker_starts document per ticket handed over, by the
// owner or by the poll itself, keyed by the ticket. A run row cannot hold it: none
// exists until the poll after the hand-over.
type BlockerStarts struct {
	client *firestore.Client
}

// NewBlockerStarts returns a BlockerStarts backed by client.
func NewBlockerStarts(client *firestore.Client) *BlockerStarts {
	return &BlockerStarts{client: client}
}

// BlockerStarts reads the named tickets' records; a ticket with none is absent.
func (s *BlockerStarts) BlockerStarts(ctx context.Context, tickets []string) (map[string]dispatcher.BlockerStart, error) {
	refs := make([]*firestore.DocumentRef, 0, len(tickets))
	for _, id := range tickets {
		refs = append(refs, s.doc(id))
	}
	snaps, err := s.client.GetAll(ctx, refs)
	if err != nil {
		return nil, fmt.Errorf("reading the blockers handed over: %w", err)
	}
	starts := map[string]dispatcher.BlockerStart{}
	for _, snap := range snaps {
		if !snap.Exists() {
			continue
		}
		var d blockerStartDoc
		if err := snap.DataTo(&d); err != nil {
			return nil, fmt.Errorf("decoding %s: %w", snap.Ref.Path, err)
		}
		starts[snap.Ref.ID] = d.start()
	}
	return starts, nil
}

// BeginBlockerStart records, at at, that ticket, last changed at from, is about to
// be handed over. It reports false, and writes nothing, when it was handed over
// before, unless that hand-over was begun from the same time, longer than
// startRetryAfter ago, and never confirmed.
func (s *BlockerStarts) BeginBlockerStart(ctx context.Context, ticket string, from, at time.Time) (bool, error) {
	begun := false
	err := s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		begun = false
		snap, err := tx.Get(s.doc(ticket))
		if err != nil && status.Code(err) != codes.NotFound {
			return err
		}
		if err == nil {
			var d blockerStartDoc
			if err := snap.DataTo(&d); err != nil {
				return err
			}
			if was := d.start(); was.Confirmed || was.Owner || !was.From.Equal(storedTime(from)) || at.Sub(was.BegunAt) <= startRetryAfter {
				return nil
			}
		}
		begun = true
		return tx.Set(s.doc(ticket), blockerStartDoc{From: from, BegunAt: storedTime(at)})
	})
	if err != nil {
		return false, fmt.Errorf("recording the start of ticket %s's hand-over: %w", ticket, err)
	}
	return begun, nil
}

// ConfirmBlockerStart records that Linear confirmed, at at, the delegation of
// ticket, last changed at from. It writes the record again when another poll
// dropped it.
func (s *BlockerStarts) ConfirmBlockerStart(ctx context.Context, ticket string, from, at time.Time) error {
	return s.merge(ctx, ticket, map[string]any{startFromField: from, startConfirmedAtField: at})
}

// RecordOwner records that at at ticket was found, or made, the owner's: handed
// over by the owner or a start, or taken back.
func (s *BlockerStarts) RecordOwner(ctx context.Context, ticket string, at time.Time) error {
	return s.merge(ctx, ticket, map[string]any{startOwnerAtField: at})
}

// RecordTold records that at at a poll said it does not start ticket, which is the
// owner's.
func (s *BlockerStarts) RecordTold(ctx context.Context, ticket string, at time.Time) error {
	return s.merge(ctx, ticket, map[string]any{startToldAtField: at})
}

// DropBlockerStart removes ticket's record of the hand-over begun at begun, so a
// later poll may hand it over. One that was confirmed, begun again or made the
// owner's since is kept.
func (s *BlockerStarts) DropBlockerStart(ctx context.Context, ticket string, begun time.Time) error {
	err := s.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(s.doc(ticket))
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		var d blockerStartDoc
		if err := snap.DataTo(&d); err != nil {
			return err
		}
		if is := d.start(); is.Confirmed || is.Owner || !d.BegunAt.Equal(storedTime(begun)) {
			return nil
		}
		return tx.Delete(s.doc(ticket))
	})
	if err != nil {
		return fmt.Errorf("dropping ticket %s's hand-over: %w", ticket, err)
	}
	return nil
}

func (s *BlockerStarts) merge(ctx context.Context, ticket string, fields map[string]any) error {
	if _, err := s.doc(ticket).Set(ctx, fields, firestore.MergeAll); err != nil {
		return fmt.Errorf("writing ticket %s's hand-over: %w", ticket, err)
	}
	return nil
}

// storedTime is t as Firestore keeps it, to the microsecond.
func storedTime(t time.Time) time.Time { return t.Truncate(time.Microsecond) }

func (s *BlockerStarts) doc(ticket string) *firestore.DocumentRef {
	return s.client.Collection(blockerStartsCollection).Doc(ticket)
}
