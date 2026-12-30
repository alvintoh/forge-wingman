package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

const (
	breakerDocID     = "breaker"
	noticeClaimLimit = 20

	classField       = "class"
	linkField        = "link"
	detailField      = "detail"
	noticeStateField = "notice_state"
	raisedAtField    = "raised_at"
	untilField       = "until"
	postedAtField    = "posted_at"
	trippedAtField   = "tripped_at"
	runIDField       = "run_id"
)

// The states a notice holds.
const (
	noticePending = "pending"
	noticeClaimed = "claimed"
	noticePosted  = "posted"
)

// Breaker keeps the settings/breaker document, whose presence holds every
// dispatch after a systemic stop.
type Breaker struct {
	client *firestore.Client
}

// NewBreaker returns a Breaker backed by client.
func NewBreaker(client *firestore.Client) *Breaker {
	return &Breaker{client: client}
}

func (b *Breaker) doc() *firestore.DocumentRef {
	return b.client.Collection(settingsCollection).Doc(breakerDocID)
}

// Trip trips the breaker for run runID's stop of class. A breaker already
// tripped keeps the stop that first tripped it.
func (b *Breaker) Trip(ctx context.Context, runID, class string, at time.Time) error {
	err := b.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		if _, err := tx.Get(b.doc()); err == nil {
			return nil
		} else if status.Code(err) != codes.NotFound {
			return err
		}
		return tx.Create(b.doc(), map[string]any{
			runIDField:     runID,
			classField:     class,
			trippedAtField: at,
		})
	})
	if err != nil && status.Code(err) != codes.AlreadyExists {
		return fmt.Errorf("tripping the breaker for run %s: %w", runID, err)
	}
	return nil
}

// Tripped reports whether the breaker is tripped.
func (b *Breaker) Tripped(ctx context.Context) (bool, error) {
	_, err := b.doc().Get(ctx)
	if status.Code(err) == codes.NotFound {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the breaker: %w", err)
	}
	return true, nil
}

// Reset clears the breaker, admitting dispatch again: an operator's runner
// reset-breaker action, never automatic.
func (b *Breaker) Reset(ctx context.Context) error {
	if _, err := b.doc().Delete(ctx); err != nil {
		return fmt.Errorf("resetting the breaker: %w", err)
	}
	return nil
}

// Notices keeps the systemic-failure notices waiting to be posted. Delivery is
// at least once: a notice whose Posted write fails is posted again once its
// claim goes stale.
type Notices struct {
	client *firestore.Client
}

// NewNotices returns a Notices backed by client.
func NewNotices(client *firestore.Client) *Notices {
	return &Notices{client: client}
}

func (n *Notices) doc(id string) *firestore.DocumentRef {
	return n.client.Collection(noticesCollection).Doc(id)
}

// Raise creates the notice, pending, unless one with its ID already exists. One
// whose Until has passed is replaced; one still standing keeps the earlier Until.
func (n *Notices) Raise(ctx context.Context, notice dispatcher.Notice, at time.Time) error {
	err := n.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		ref := n.doc(notice.ID)
		snap, err := tx.Get(ref)
		if status.Code(err) == codes.NotFound {
			return tx.Create(ref, noticeData(notice, at))
		}
		if err != nil {
			return err
		}
		until, _ := snap.Data()[untilField].(time.Time)
		switch {
		case until.IsZero():
			return nil
		case !until.After(at):
			return tx.Set(ref, noticeData(notice, at))
		case notice.Until.Before(until):
			return tx.Update(ref, []firestore.Update{{Path: untilField, Value: notice.Until}})
		}
		return nil
	})
	if err != nil && status.Code(err) != codes.AlreadyExists {
		return fmt.Errorf("raising notice %s: %w", notice.ID, err)
	}
	return nil
}

// noticeData is the document a pending notice is created as.
func noticeData(notice dispatcher.Notice, at time.Time) map[string]any {
	data := map[string]any{
		classField:       notice.Class,
		linkField:        notice.Link,
		detailField:      notice.Detail,
		noticeStateField: noticePending,
		raisedAtField:    at,
	}
	if !notice.Until.IsZero() {
		data[untilField] = notice.Until
	}
	return data
}

// Claim takes every pending notice, and any claimed before staleBefore, by
// marking it claimed at at in one transaction. Pending and stale notices are
// read apart, so claims still fresh never crowd a pending one out.
func (n *Notices) Claim(ctx context.Context, at, staleBefore time.Time) ([]dispatcher.Notice, error) {
	var claimed []dispatcher.Notice
	err := n.client.RunTransaction(ctx, func(ctx context.Context, tx *firestore.Transaction) error {
		claimed = nil
		current, err := n.claimable(tx, n.client.Collection(noticesCollection), staleBefore)
		if err != nil {
			return err
		}
		for _, snap := range current {
			if err := tx.Update(snap.Ref, []firestore.Update{
				{Path: noticeStateField, Value: noticeClaimed},
				{Path: claimedAtField, Value: at},
			}); err != nil {
				return err
			}
			claimed = append(claimed, noticeFromDoc(snap.Ref.ID, snap.Data()))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("claiming notices: %w", err)
	}
	return claimed, nil
}

// claimable reads the pending notices in notices and those claimed before
// staleBefore.
func (n *Notices) claimable(tx *firestore.Transaction, notices *firestore.CollectionRef, staleBefore time.Time) ([]*firestore.DocumentSnapshot, error) {
	pending, err := allDocs(tx.Documents(notices.Where(noticeStateField, "==", noticePending).Limit(noticeClaimLimit)))
	if err != nil {
		return nil, err
	}
	stale, err := allDocs(tx.Documents(notices.Where(claimedAtField, "<", staleBefore).Limit(noticeClaimLimit)))
	if err != nil {
		return nil, err
	}
	return append(pending, stale...), nil
}

// noticeFromDoc reads a notice from the data of the document id names.
func noticeFromDoc(id string, data map[string]any) dispatcher.Notice {
	class, _ := data[classField].(string)
	link, _ := data[linkField].(string)
	detail, _ := data[detailField].(string)
	return dispatcher.Notice{ID: id, Class: class, Detail: detail, Link: link}
}

// allDocs reads every document iter yields.
func allDocs(iter *firestore.DocumentIterator) ([]*firestore.DocumentSnapshot, error) {
	defer iter.Stop()
	var snaps []*firestore.DocumentSnapshot
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			return snaps, nil
		}
		if err != nil {
			return nil, err
		}
		snaps = append(snaps, snap)
	}
}

// transition applies updates to the notice.
func (n *Notices) transition(ctx context.Context, id string, updates []firestore.Update) error {
	_, err := n.doc(id).Update(ctx, updates)
	return err
}

// Posted marks a claimed notice posted, so no poll takes it again.
func (n *Notices) Posted(ctx context.Context, id string, at time.Time) error {
	if err := n.transition(ctx, id, []firestore.Update{
		{Path: noticeStateField, Value: noticePosted},
		{Path: postedAtField, Value: at},
		{Path: claimedAtField, Value: firestore.Delete},
	}); err != nil {
		return fmt.Errorf("marking notice %s posted: %w", id, err)
	}
	return nil
}

// Clear removes the notice, so raising its ID again creates it anew. A notice a
// poll has claimed is left for that poll to post and mark posted, and a later
// Clear removes it; a notice that does not exist is not an error. The state is
// read and the delete made in one transaction, so a claim cannot land between.
func (n *Notices) Clear(ctx context.Context, id string) error {
	ref := n.doc(id)
	err := n.client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
		snap, err := tx.Get(ref)
		if status.Code(err) == codes.NotFound {
			return nil
		}
		if err != nil {
			return err
		}
		if state, _ := snap.Data()[noticeStateField].(string); state == noticeClaimed {
			return nil
		}
		return tx.Delete(ref)
	})
	if err != nil {
		return fmt.Errorf("clearing notice %s: %w", id, err)
	}
	return nil
}

// Unclaim returns a claimed notice to pending for the next poll.
func (n *Notices) Unclaim(ctx context.Context, id string) error {
	if err := n.transition(ctx, id, []firestore.Update{
		{Path: noticeStateField, Value: noticePending},
		{Path: claimedAtField, Value: firestore.Delete},
	}); err != nil {
		return fmt.Errorf("unclaiming notice %s: %w", id, err)
	}
	return nil
}
