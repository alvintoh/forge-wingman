package store

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"cloud.google.com/go/firestore"
	"google.golang.org/api/iterator"
)

// maxCopyBatchWrites bounds the writes in one commit of a database copy;
// Firestore refuses a batch above 500, and 400 leaves headroom.
const maxCopyBatchWrites = 400

// maxCopyProblems bounds the mismatches a failed verification names.
const maxCopyProblems = 10

// ErrCopyMismatch marks a copy whose destination does not equal its source.
var ErrCopyMismatch = errors.New("copied database differs from its source")

// CopyOptions says what CopyDatabase copies. From and To name the databases
// the two clients are bound to: a client does not expose its own name, and the
// check that they differ needs one.
type CopyOptions struct {
	From, To string
	// Collections limits the copy to these root collections; empty means every
	// root collection of the source.
	Collections []string
	// DryRun counts what would be copied and writes nothing.
	DryRun bool
}

// CopiedPath is the number of documents found at one collection path.
type CopiedPath struct {
	Path      string
	Documents int
}

// CopyResult lists every collection path the copy walked, subcollections
// included.
type CopyResult struct {
	Paths []CopiedPath
}

// Documents is the total number of documents across every path.
func (r CopyResult) Documents() int {
	n := 0
	for _, p := range r.Paths {
		n += p.Documents
	}
	return n
}

// Validate refuses options that would copy a database onto itself or name no
// root collection.
func (o CopyOptions) Validate() error {
	if strings.TrimSpace(o.From) == "" || strings.TrimSpace(o.To) == "" {
		return errors.New("copy needs a source and a destination database")
	}
	if o.From == o.To {
		return fmt.Errorf("copy source and destination are both %q", o.From)
	}
	seen := map[string]bool{}
	for _, c := range o.Collections {
		if strings.TrimSpace(c) == "" || c != strings.TrimSpace(c) || strings.Contains(c, "/") {
			return fmt.Errorf("collection name %q is not a root collection", c)
		}
		if seen[c] {
			return fmt.Errorf("collection %q is named twice", c)
		}
		seen[c] = true
	}
	return nil
}

// splitBatches returns the [start, end) ranges that cover n items in groups of
// at most size.
func splitBatches(n, size int) [][2]int {
	var out [][2]int
	for start := 0; start < n; start += size {
		out = append(out, [2]int{start, min(start+size, n)})
	}
	return out
}

// CopyDatabase copies every document of from's root collections, with the same
// ids and every subcollection, into to with a full overwrite, so a repeat
// changes nothing. It only writes to; nothing is deleted. After a live copy it
// re-reads both databases and returns an error wrapping ErrCopyMismatch if any
// path differs.
func CopyDatabase(ctx context.Context, from, to *firestore.Client, opts CopyOptions) (CopyResult, error) {
	if err := opts.Validate(); err != nil {
		return CopyResult{}, err
	}
	roots := slices.Clone(opts.Collections)
	if len(roots) == 0 {
		cols, err := from.Collections(ctx).GetAll()
		if err != nil {
			return CopyResult{}, fmt.Errorf("listing root collections of %q: %w", opts.From, err)
		}
		for _, c := range cols {
			roots = append(roots, c.ID)
		}
	}
	var res CopyResult
	for _, root := range roots {
		if err := copyCollection(ctx, from, to, root, opts.DryRun, &res); err != nil {
			return res, err
		}
	}
	if opts.DryRun {
		return res, nil
	}
	return res, verifyCopy(ctx, from, to, opts, res)
}

// copyCollection copies one collection path and recurses into the
// subcollections of every document, including a document that holds only
// subcollections.
func copyCollection(ctx context.Context, from, to *firestore.Client, path string, dryRun bool, res *CopyResult) error {
	refs, err := from.Collection(path).DocumentRefs(ctx).GetAll()
	if err != nil {
		return fmt.Errorf("listing %s: %w", path, err)
	}
	var snaps []*firestore.DocumentSnapshot
	for _, r := range splitBatches(len(refs), maxCopyBatchWrites) {
		got, err := from.GetAll(ctx, refs[r[0]:r[1]])
		if err != nil {
			return fmt.Errorf("reading %s: %w", path, err)
		}
		for _, s := range got {
			if s.Exists() {
				snaps = append(snaps, s)
			}
		}
	}
	res.Paths = append(res.Paths, CopiedPath{Path: path, Documents: len(snaps)})
	if !dryRun {
		for _, r := range splitBatches(len(snaps), maxCopyBatchWrites) {
			if err := writeChunk(ctx, to, path, snaps[r[0]:r[1]]); err != nil {
				return err
			}
		}
	}
	for _, ref := range refs {
		subs, err := ref.Collections(ctx).GetAll()
		if err != nil {
			return fmt.Errorf("listing subcollections of %s/%s: %w", path, ref.ID, err)
		}
		for _, sub := range subs {
			if err := copyCollection(ctx, from, to, path+"/"+ref.ID+"/"+sub.ID, dryRun, res); err != nil {
				return err
			}
		}
	}
	return nil
}

// readCollection returns every document's data at one path, by id.
func readCollection(ctx context.Context, c *firestore.Client, path string) (map[string]map[string]any, error) {
	out := map[string]map[string]any{}
	it := c.Collection(path).Documents(ctx)
	defer it.Stop()
	for {
		s, err := it.Next()
		if errors.Is(err, iterator.Done) {
			return out, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", path, err)
		}
		out[s.Ref.ID] = s.Data()
	}
}

// diffCollection names what differs between a source and a destination at one
// path: a document count, a missing document, or changed data.
func diffCollection(path string, src, dst map[string]map[string]any) []string {
	var problems []string
	if len(src) != len(dst) {
		problems = append(problems, fmt.Sprintf("%s: %d documents in the source, %d in the destination", path, len(src), len(dst)))
	}
	ids := make([]string, 0, len(src))
	for id := range src {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		got, ok := dst[id]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("%s/%s: missing from the destination", path, id))
		case !reflect.DeepEqual(src[id], got):
			problems = append(problems, fmt.Sprintf("%s/%s: data differs", path, id))
		}
	}
	return problems
}

// verifyCopy re-reads every copied path on both sides and fails on any
// difference.
func verifyCopy(ctx context.Context, from, to *firestore.Client, opts CopyOptions, res CopyResult) error {
	var problems []string
	for _, p := range res.Paths {
		src, err := readCollection(ctx, from, p.Path)
		if err != nil {
			return err
		}
		dst, err := readCollection(ctx, to, p.Path)
		if err != nil {
			return err
		}
		problems = append(problems, diffCollection(p.Path, src, dst)...)
	}
	if len(problems) == 0 {
		return nil
	}
	shown := problems[:min(len(problems), maxCopyProblems)]
	return fmt.Errorf("%w: %q to %q, %d problems: %s", ErrCopyMismatch, opts.From, opts.To, len(problems), strings.Join(shown, "; "))
}

// writeChunk sets each snapshot at the same path in to and waits for every
// write to land.
func writeChunk(ctx context.Context, to *firestore.Client, path string, snaps []*firestore.DocumentSnapshot) error {
	bw := to.BulkWriter(ctx)
	jobs := make([]*firestore.BulkWriterJob, 0, len(snaps))
	for _, s := range snaps {
		job, err := bw.Set(to.Collection(path).Doc(s.Ref.ID), s.Data())
		if err != nil {
			bw.End()
			return fmt.Errorf("writing %s/%s: %w", path, s.Ref.ID, err)
		}
		jobs = append(jobs, job)
	}
	bw.End()
	for i, job := range jobs {
		if _, err := job.Results(); err != nil {
			return fmt.Errorf("writing %s/%s: %w", path, snaps[i].Ref.ID, err)
		}
	}
	return nil
}
