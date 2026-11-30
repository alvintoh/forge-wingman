package store

import (
	"context"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

const (
	reviewWIPDocID = "review-wip"
	reviewWIPField = "review_wip"
)

// ReviewWIP keeps the owner's Review WIP in the owner database: how many open
// pull requests may await the owner's review before another run starts, which
// the surface sets and every poll reads (adr/0019). None saved is not a default
// of its own: the reader falls back to the dispatcher's environment value.
type ReviewWIP struct {
	setting intSetting
}

// NewReviewWIP returns a ReviewWIP backed by client, which must be one opened
// on OwnerDatabase.
func NewReviewWIP(client *firestore.Client) *ReviewWIP {
	return &ReviewWIP{setting: intSetting{
		client: client, docID: reviewWIPDocID, field: reviewWIPField, name: "review WIP",
		min: dispatcher.MinReviewWIP, max: dispatcher.MaxReviewWIP,
	}}
}

// Saved returns the saved Review WIP and whether one is saved. A stored value
// that is not a whole number in range is an error, so the reader falls back to
// the environment's value rather than admit against one it did not choose.
func (r *ReviewWIP) Saved(ctx context.Context) (int, bool, error) { return r.setting.saved(ctx) }

// Set saves the Review WIP, effective from the next poll.
func (r *ReviewWIP) Set(ctx context.Context, n int, at time.Time) error {
	return r.setting.set(ctx, n, at)
}
