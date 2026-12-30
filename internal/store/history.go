package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"

	"github.com/alvintoh/forge-wingman/internal/runner"
)

// SettledRun is one settled run as the run history lists it: how it ended and
// whether its PR was merged. It carries no ticket text.
type SettledRun struct {
	Run    string
	Ticket string
	// Repo is the repository the run was queued for as owner/name; empty when
	// the row records none.
	Repo       string
	Outcome    runner.Outcome
	StopReason runner.StopReason
	WaitReason runner.WaitReason
	Merged     bool
	// Cancelled is whether the owner cancelled the run from its inbox row.
	Cancelled bool
	// Removed is whether the owner removed the running run from the list.
	Removed   bool
	SettledAt time.Time
}

// RecentSettled returns the limit most recently settled runs, newest first. A
// row carrying no settlement is never listed.
func (r *Records) RecentSettled(ctx context.Context, limit int) ([]SettledRun, error) {
	runs, _, err := r.settledPage(ctx, nil, limit)
	return runs, err
}

// settledPage reads up to limit settled runs, newest first, after the given
// snapshot, or from the newest when after is nil. It also returns the last
// snapshot read, for the next page.
func (r *Records) settledPage(ctx context.Context, after *firestore.DocumentSnapshot, limit int) ([]SettledRun, *firestore.DocumentSnapshot, error) {
	q := r.client.Collection(runsCollection).
		Where(settledAtField, ">", time.Time{}).
		OrderBy(settledAtField, firestore.Desc)
	if after != nil {
		q = q.StartAfter(after)
	}
	iter := q.Limit(limit).
		Select(ticketIDField, repoField, outcomeField, stopReasonField, waitReasonField, settledAtField,
			mergedByOwnerAtField, rewriteMergedAtField, cancelledByOwnerAtField, removedAtField).
		Documents(ctx)
	defer iter.Stop()
	var out []SettledRun
	var last *firestore.DocumentSnapshot
	for {
		snap, err := iter.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("listing the settled runs: %w", err)
		}
		out = append(out, historyRun(snap.Ref.ID, snap.Data()))
		last = snap
	}
	return out, last, nil
}

// settledScanLimit is how many of the newest settled runs a read scoped to one
// repository scans at most: that repository's runs among them are all it can list.
const settledScanLimit = 500

// settledScanPage is how many settled runs a scoped read fetches at a time; it
// stops at the first page that completes its limit.
const settledScanPage = 100

// RecentSettledFor returns repo's own limit most recently settled runs, newest
// first, repo compared without regard to case. It pages through the newest
// settled runs of every repository, stopping once it has limit or has scanned
// settledScanLimit, so it needs no index of its own.
func (r *Records) RecentSettledFor(ctx context.Context, repo string, limit int) ([]SettledRun, error) {
	return r.recentSettledFor(ctx, repo, limit, settledScanLimit, settledScanPage)
}

// recentSettledFor is RecentSettledFor over at most scan settled runs, page at a time.
func (r *Records) recentSettledFor(ctx context.Context, repo string, limit, scan, page int) ([]SettledRun, error) {
	out := []SettledRun{}
	var after *firestore.DocumentSnapshot
	for scanned := 0; scanned < scan && len(out) < limit; {
		n := min(page, scan-scanned)
		runs, last, err := r.settledPage(ctx, after, n)
		if err != nil {
			return nil, err
		}
		for _, run := range runs {
			if len(out) < limit && strings.EqualFold(run.Repo, repo) {
				out = append(out, run)
			}
		}
		scanned += len(runs)
		if len(runs) < n {
			break
		}
		after = last
	}
	return out, nil
}

// historyRun reads one row as a history entry.
func historyRun(id string, row map[string]any) SettledRun {
	run := SettledRun{
		Run:        id,
		Ticket:     str(row, ticketIDField),
		Repo:       str(row, repoField),
		Outcome:    runner.Outcome(str(row, outcomeField)),
		StopReason: runner.StopReason(str(row, stopReasonField)),
		WaitReason: runner.WaitReason(str(row, waitReasonField)),
		Merged:     settledMerged(row),
	}
	run.SettledAt, _ = row[settledAtField].(time.Time)
	cancelled, _ := row[cancelledByOwnerAtField].(time.Time)
	run.Cancelled = !cancelled.IsZero()
	run.Removed = removedRow(row)
	return run
}

// settledMerged reports whether row's PR was merged: by the owner through the
// surface, or by a merge the dispatcher's poll measured.
func settledMerged(row map[string]any) bool {
	_, polled := row[rewriteMergedAtField].(time.Time)
	// Finalize writes the owner's merge time as the zero time until a merge sets it.
	byOwner, _ := row[mergedByOwnerAtField].(time.Time)
	return polled || !byOwner.IsZero()
}
