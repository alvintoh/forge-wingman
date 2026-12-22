package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrCleanupRefused marks a cleanup that deleted nothing because an old
// document has no counterpart at its new path, or no kind owns it.
var ErrCleanupRefused = errors.New("dispatch cleanup refused")

// The collection that once held every kind of record, one id prefix per kind
// and the singletons by their own ids; only the cleanup still names it.
const oldDispatchCollection = "dispatch"

// retiredDispatchDocID is the document no code reads any more; the cleanup
// deletes it with the rest.
const retiredDispatchDocID = "autonomy"

// oldPrefixes maps the id prefixes of the old collection to the kind and
// collection their records live in now.
var oldPrefixes = []struct{ prefix, kind, collection string }{
	{"notice-", "notice", noticesCollection},
	{"webhook-", "webhook", webhookSessionsCollection},
	{"session-", "session", sessionBindingsCollection},
	{"rejected-", "rejected", rejectedTicketsCollection},
	{"unfound-", "unfound", unfoundPRsCollection},
	{"ruleset-required-", "ruleset", rulesetMarksCollection},
}

// oldSingletons are the ids of the old collection that moved unchanged to the
// settings collection.
var oldSingletons = []string{
	ledgerDocID, breakerDocID, pollClockDocID, peakModeDocID, autoMergeSwitchDocID, openRewritesDocID, phaseWakeDocID,
}

// newPath is where a document of the old collection lives now.
type newPath struct {
	Kind       string
	Collection string
	ID         string
}

// newPathOf maps an id of the old collection to its new path, and reports
// false for an id no kind owns.
func newPathOf(id string) (newPath, bool) {
	for _, p := range oldPrefixes {
		if rest, ok := strings.CutPrefix(id, p.prefix); ok && rest != "" {
			return newPath{Kind: p.kind, Collection: p.collection, ID: rest}, true
		}
	}
	for _, s := range oldSingletons {
		if id == s {
			return newPath{Kind: s, Collection: settingsCollection, ID: s}, true
		}
	}
	return newPath{}, false
}

// CleanupCounts is how many old documents of one kind exist, and how many of
// them have a document at their new path.
type CleanupCounts struct {
	Old, AtNew int
}

// CleanupResult is what one cleanup found and did.
type CleanupResult struct {
	Kinds map[string]CleanupCounts
	// Retired holds the ids deleted without a counterpart, and Unmapped the
	// ids no kind owns, which refuse the cleanup.
	Retired, Unmapped []string
	// Deleted is how many old documents were removed; zero in a dry run.
	Deleted int
}

// Settled reports whether every old document has its counterpart and none is
// unowned, so deleting the old ones loses nothing.
func (r CleanupResult) Settled() bool {
	for _, c := range r.Kinds {
		if c.AtNew != c.Old {
			return false
		}
	}
	return len(r.Unmapped) == 0
}

// OldCount is how many old documents the cleanup found, retired ones included:
// what a live run deletes.
func (r CleanupResult) OldCount() int {
	n := len(r.Retired)
	for _, c := range r.Kinds {
		n += c.Old
	}
	return n
}

// CleanupDispatch deletes the documents of the old dispatch collection once
// every one of them has a document at the path its kind lives at now. It
// refuses, deleting nothing, wrapping ErrCleanupRefused, when any old document
// lacks its counterpart or no kind owns it. The retired document is deleted
// with the rest. A dry run reads and reports only.
func CleanupDispatch(ctx context.Context, client *firestore.Client, dryRun bool) (CleanupResult, error) {
	res := CleanupResult{Kinds: map[string]CleanupCounts{}}
	var old []*firestore.DocumentRef
	it := client.Collection(oldDispatchCollection).Documents(ctx)
	defer it.Stop()
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return res, fmt.Errorf("reading the old dispatch collection: %w", err)
		}
		id := snap.Ref.ID
		if id == retiredDispatchDocID {
			res.Retired = append(res.Retired, id)
			old = append(old, snap.Ref)
			continue
		}
		to, ok := newPathOf(id)
		if !ok {
			res.Unmapped = append(res.Unmapped, id)
			continue
		}
		counts := res.Kinds[to.Kind]
		counts.Old++
		switch _, err := client.Collection(to.Collection).Doc(to.ID).Get(ctx); {
		case err == nil:
			counts.AtNew++
		case status.Code(err) != codes.NotFound:
			return res, fmt.Errorf("reading %s/%s: %w", to.Collection, to.ID, err)
		}
		res.Kinds[to.Kind] = counts
		old = append(old, snap.Ref)
	}
	if !res.Settled() {
		return res, fmt.Errorf("%w: %s", ErrCleanupRefused, res.problems())
	}
	if dryRun {
		return res, nil
	}
	for _, ref := range old {
		if _, err := ref.Delete(ctx); err != nil {
			return res, fmt.Errorf("deleting %s: %w", ref.Path, err)
		}
		res.Deleted++
	}
	return res, nil
}

// problems names each kind short of its counterparts and each unowned id.
func (r CleanupResult) problems() string {
	var out []string
	for kind, c := range r.Kinds {
		if c.AtNew != c.Old {
			out = append(out, fmt.Sprintf("%s: %d old, %d at the new path", kind, c.Old, c.AtNew))
		}
	}
	slices.Sort(out)
	if len(r.Unmapped) > 0 {
		out = append(out, fmt.Sprintf("no kind owns %v", r.Unmapped))
	}
	return strings.Join(out, "; ")
}
