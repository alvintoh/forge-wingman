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
	startConfirmedAtField   = "confirmed_at"
	startTakenBackAtField   = "taken_back_at"
)

// blockerStartDoc is one ticket's hand-over. It is kept once the ticket closes, so
// one reopened is not handed over again.
type blockerStartDoc struct {
	From        time.Time `firestore:"ticket_updated_at"`
	BegunAt     time.Time `firestore:"begun_at"`
	ConfirmedAt time.Time `firestore:"confirmed_at,omitempty"`
	TakenBackAt time.Time `firestore:"taken_back_at,omitempty"`
}

func (d blockerStartDoc) start() dispatcher.BlockerStart {
	return dispatcher.BlockerStart{From: d.From, Confirmed: !d.ConfirmedAt.IsZero(), TakenBack: !d.TakenBackAt.IsZero()}
}

// BlockerStarts keeps one blocker_starts document per ticket the poll handed over
// by itself, keyed by the ticket. A run row cannot hold it: none exists until the
// poll after the hand-over.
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
// before, unless that hand-over was begun from the same time and never confirmed.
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
			if was := d.start(); was.Confirmed || was.TakenBack || !was.From.Equal(from) {
				return nil
			}
		}
		begun = true
		return tx.Set(s.doc(ticket), blockerStartDoc{From: from, BegunAt: at})
	})
	if err != nil {
		return false, fmt.Errorf("recording the start of ticket %s's hand-over: %w", ticket, err)
	}
	return begun, nil
}

// ConfirmBlockerStart records that Linear confirmed ticket's delegation at at.
func (s *BlockerStarts) ConfirmBlockerStart(ctx context.Context, ticket string, at time.Time) error {
	return s.set(ctx, ticket, startConfirmedAtField, at)
}

// RecordTakenBack records that a poll found ticket's delegate removed at at.
func (s *BlockerStarts) RecordTakenBack(ctx context.Context, ticket string, at time.Time) error {
	return s.set(ctx, ticket, startTakenBackAtField, at)
}

// DropBlockerStart removes ticket's record, so a later poll may hand it over.
func (s *BlockerStarts) DropBlockerStart(ctx context.Context, ticket string) error {
	if _, err := s.doc(ticket).Delete(ctx); err != nil {
		return fmt.Errorf("dropping ticket %s's hand-over: %w", ticket, err)
	}
	return nil
}

func (s *BlockerStarts) set(ctx context.Context, ticket, field string, at time.Time) error {
	if _, err := s.doc(ticket).Update(ctx, []firestore.Update{{Path: field, Value: at}}); err != nil {
		return fmt.Errorf("writing %s of ticket %s's hand-over: %w", field, ticket, err)
	}
	return nil
}

func (s *BlockerStarts) doc(ticket string) *firestore.DocumentRef {
	return s.client.Collection(blockerStartsCollection).Doc(ticket)
}
