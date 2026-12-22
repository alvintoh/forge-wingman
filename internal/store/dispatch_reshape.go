package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// ErrReshapeMismatch marks a reshape whose copied documents differ from their
// source.
var ErrReshapeMismatch = errors.New("reshaped document differs from its source")

// ReshapeCounts is what a reshape found of one kind of record. In a dry run
// Copied counts the documents a live run would copy.
type ReshapeCounts struct {
	Found, Copied, Present int
	// After is how many of the found documents exist at their new path: read
	// back after a live run, and the present ones in a dry run.
	After int
}

// ReshapeResult is what one reshape did, by kind, and the ids it left alone.
type ReshapeResult struct {
	Kinds    map[string]ReshapeCounts
	Unmapped []string
}

// ReshapeDispatch copies every document of the dispatch collection to the path
// its kind lives at now. It creates a document only where none exists, so a
// newer write at the new path wins and a repeat copies nothing, and it deletes
// nothing. After a live run it re-reads what it copied and returns an error
// wrapping ErrReshapeMismatch if any differs from its source.
func ReshapeDispatch(ctx context.Context, client *firestore.Client, dryRun bool) (ReshapeResult, error) {
	res := ReshapeResult{Kinds: map[string]ReshapeCounts{}}
	var made []reshapedDoc
	var targets []reshapeTarget
	it := client.Collection(dispatchCollection).Documents(ctx)
	defer it.Stop()
	for {
		snap, err := it.Next()
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return res, fmt.Errorf("reading the dispatch collection: %w", err)
		}
		to, ok := reshapeDispatchID(snap.Ref.ID)
		if !ok {
			res.Unmapped = append(res.Unmapped, snap.Ref.ID)
			continue
		}
		counts := res.Kinds[to.Kind]
		counts.Found++
		ref := client.Collection(to.Collection).Doc(to.ID)
		created, err := createIfAbsent(ctx, ref, snap.Data(), dryRun)
		if err != nil {
			return res, fmt.Errorf("copying dispatch/%s to %s/%s: %w", snap.Ref.ID, to.Collection, to.ID, err)
		}
		if created {
			counts.Copied++
			made = append(made, reshapedDoc{ref, snap.Data()})
		} else {
			counts.Present++
		}
		res.Kinds[to.Kind] = counts
		targets = append(targets, reshapeTarget{to.Kind, ref})
	}
	if dryRun {
		for kind, c := range res.Kinds {
			c.After = c.Present
			res.Kinds[kind] = c
		}
		return res, nil
	}
	for _, t := range targets {
		_, err := t.ref.Get(ctx)
		if status.Code(err) == codes.NotFound {
			continue
		}
		if err != nil {
			return res, fmt.Errorf("counting %s: %w", t.ref.Path, err)
		}
		c := res.Kinds[t.kind]
		c.After++
		res.Kinds[t.kind] = c
	}
	if err := verifyReshaped(ctx, made); err != nil {
		return res, err
	}
	return res, res.shortfall()
}

// reshapeTarget is a document's destination and the kind it belongs to.
type reshapeTarget struct {
	kind string
	ref  *firestore.DocumentRef
}

// shortfall fails when a kind has fewer documents at its destination than it
// found at the source.
func (r ReshapeResult) shortfall() error {
	var short []string
	for kind, c := range r.Kinds {
		if c.After < c.Found {
			short = append(short, fmt.Sprintf("%s: %d found, %d at the destination", kind, c.Found, c.After))
		}
	}
	if len(short) == 0 {
		return nil
	}
	slices.Sort(short)
	return fmt.Errorf("%w: %v", ErrReshapeMismatch, short)
}

// reshapedDoc is a document a reshape created and the data it copied.
type reshapedDoc struct {
	ref  *firestore.DocumentRef
	data map[string]any
}

// verifyReshaped re-reads what a reshape created and fails on a document that
// is missing or differs.
func verifyReshaped(ctx context.Context, made []reshapedDoc) error {
	var problems []string
	for _, c := range made {
		got, err := c.ref.Get(ctx)
		switch {
		case status.Code(err) == codes.NotFound:
			problems = append(problems, c.ref.Path+": missing after the copy")
		case err != nil:
			return fmt.Errorf("verifying %s: %w", c.ref.Path, err)
		case !reflect.DeepEqual(c.data, got.Data()):
			problems = append(problems, c.ref.Path+": data differs")
		}
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return fmt.Errorf("%w: %d documents, first %v", ErrReshapeMismatch, len(problems), problems[:min(len(problems), maxCopyProblems)])
	}
	return nil
}

// createIfAbsent creates ref with data unless it exists, reporting whether it
// did; a dry run reports what it would create and writes nothing.
func createIfAbsent(ctx context.Context, ref *firestore.DocumentRef, data map[string]any, dryRun bool) (bool, error) {
	if _, err := ref.Get(ctx); err == nil {
		return false, nil
	} else if status.Code(err) != codes.NotFound {
		return false, err
	}
	if dryRun {
		return true, nil
	}
	if _, err := ref.Create(ctx, data); status.Code(err) == codes.AlreadyExists {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, nil
}
