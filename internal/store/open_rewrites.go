package store

import (
	"context"
	"fmt"
	"sort"
	"time"

	"cloud.google.com/go/firestore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

// The open runner PRs as each poll measures them, one field per repository of
// one document: a poll replaces its own repository's field, so a repository
// whose listing failed keeps the entries the poll before it recorded.
const (
	openRewritesDocID          = "open-rewrites"
	openRewritesReadAtField    = "read_at"
	openRewritesPRsField       = "prs"
	openRewritePRField         = "pr"
	openRewriteTitleField      = "title"
	openRewriteURLField        = "url"
	openRewriteOpenedAtField   = "opened_at"
	openRewriteHeadSHAField    = "head_sha"
	openRewriteAgentField      = "agent_lines"
	openRewriteOwnerField      = "owner_lines"
	openRewriteUnmeasuredField = "unmeasured_commits"
)

// OpenRewrites keeps the settings/open-rewrites document: every open runner
// PR's lines so far, keyed by the repository it lives in. Only a listed
// repository's field is replaced, and one a poll no longer lists is pruned.
type OpenRewrites struct {
	client *firestore.Client
	ops    openRewriteOps
}

// openRewriteOps are the record's document reads and writes. NewOpenRewrites
// wires them to the Firestore client, and a test supplies its own so the read
// and write failures are exercised without the emulator.
type openRewriteOps struct {
	get   func(ctx context.Context) (map[string]any, error)
	write func(ctx context.Context, mutate func(row map[string]any) map[string]any) error
}

// NewOpenRewrites returns an OpenRewrites backed by client.
func NewOpenRewrites(client *firestore.Client) *OpenRewrites {
	o := &OpenRewrites{client: client}
	o.ops.get = func(ctx context.Context) (map[string]any, error) {
		snap, err := getOrLegacy(ctx, o.doc(), legacyDoc(client, "", openRewritesDocID))
		if status.Code(err) == codes.NotFound {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return snap.Data(), nil
	}
	o.ops.write = func(ctx context.Context, mutate func(row map[string]any) map[string]any) error {
		return client.RunTransaction(ctx, func(_ context.Context, tx *firestore.Transaction) error {
			row := map[string]any{}
			snap, err := txGetOrLegacy(tx, o.doc(), legacyDoc(client, "", openRewritesDocID))
			if err == nil {
				if data := snap.Data(); data != nil {
					row = data
				}
			} else if status.Code(err) != codes.NotFound {
				return err
			}
			return tx.Set(o.doc(), mutate(row))
		})
	}
	return o
}

func (o *OpenRewrites) doc() *firestore.DocumentRef {
	return o.client.Collection(settingsCollection).Doc(openRewritesDocID)
}

// Read returns every kept PR, oldest opened first, each naming its repository.
// A document missing entirely is no kept PR rather than an error.
func (o *OpenRewrites) Read(ctx context.Context) ([]dispatcher.OpenRewrite, error) {
	fields, err := o.Fields(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]dispatcher.OpenRewrite, 0, len(fields))
	for _, field := range fields {
		out = append(out, field.PRs...)
	}
	orderOpenRewrites(out)
	return out, nil
}

// orderOpenRewrites sorts prs oldest opened first, by repository and then by
// number when two opened at the same moment.
func orderOpenRewrites(prs []dispatcher.OpenRewrite) {
	sort.SliceStable(prs, func(i, j int) bool { return openRewriteBefore(prs[i], prs[j]) })
}

// openRewriteBefore reports whether a comes before b in the record's order, which
// the reader returns and the trim drops from the front of.
func openRewriteBefore(a, b dispatcher.OpenRewrite) bool {
	if !a.OpenedAt.Equal(b.OpenedAt) {
		return a.OpenedAt.Before(b.OpenedAt)
	}
	if a.Repo != b.Repo {
		return a.Repo < b.Repo
	}
	return a.PR < b.PR
}

// Fields returns each repository's field, its PRs and when they were read, so
// a reader can tell how old the entries are. A document missing entirely is no
// field rather than an error.
func (o *OpenRewrites) Fields(ctx context.Context) (map[string]dispatcher.OpenRewriteField, error) {
	row, err := o.ops.get(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading the open rewrites: %w", err)
	}
	out := make(map[string]dispatcher.OpenRewriteField, len(row))
	for key, raw := range row {
		repo := repoOfDocKey(key)
		field, _ := raw.(map[string]any)
		var stored dispatcher.OpenRewriteField
		stored.ReadAt, _ = field[openRewritesReadAtField].(time.Time)
		list, _ := field[openRewritesPRsField].([]any)
		for _, item := range list {
			pr, _ := item.(map[string]any)
			stored.PRs = append(stored.PRs, openRewriteOf(repo, pr))
		}
		out[repo] = stored
	}
	return out, nil
}

// Record replaces repo's field of the record with field in one transaction:
// two repositories written at once keep both their fields, and the oldest
// opened PR beyond OpenRewritesKept is dropped after each replacement. A field
// stored with a later read time is left as it is, so of two overlapping polls
// the older listing never replaces the newer.
func (o *OpenRewrites) Record(ctx context.Context, repo string, field dispatcher.OpenRewriteField) error {
	key := repoDocKey(repo)
	err := o.ops.write(ctx, func(row map[string]any) map[string]any {
		stored, _ := row[key].(map[string]any)
		if readAt, ok := stored[openRewritesReadAtField].(time.Time); ok && readAt.After(field.ReadAt) {
			return row
		}
		row[key] = map[string]any{openRewritesReadAtField: field.ReadAt, openRewritesPRsField: openRewriteRows(field.PRs)}
		return trimOpenRewrites(row)
	})
	if err != nil {
		return fmt.Errorf("recording the open rewrites of %s: %w", repo, err)
	}
	return nil
}

// Prune drops, in one transaction, the field of every repository repos does not
// name. An empty repos drops nothing: the poll passes an empty allowlist both
// when it holds no repository and when it could not be read, and an unread
// allowlist must not wipe the record.
func (o *OpenRewrites) Prune(ctx context.Context, repos []string) error {
	if len(repos) == 0 {
		return nil
	}
	keep := make(map[string]bool, len(repos))
	for _, repo := range repos {
		keep[repoDocKey(repo)] = true
	}
	err := o.ops.write(ctx, func(row map[string]any) map[string]any {
		for key := range row {
			if !keep[key] {
				delete(row, key)
			}
		}
		return row
	})
	if err != nil {
		return fmt.Errorf("pruning the open rewrites: %w", err)
	}
	return nil
}

// openRewriteRows encodes prs as the document stores them, each title cut as a
// merged PR's title is.
func openRewriteRows(prs []dispatcher.OpenRewrite) []any {
	rows := make([]any, 0, len(prs))
	for _, pr := range prs {
		row := map[string]any{}
		row[openRewritePRField] = int64(pr.PR)
		row[openRewriteTitleField] = titleText(pr.Title)
		row[openRewriteURLField] = pr.URL
		row[openRewriteOpenedAtField] = pr.OpenedAt
		row[openRewriteHeadSHAField] = pr.HeadSHA
		row[openRewriteAgentField] = pr.AgentLines
		row[openRewriteOwnerField] = pr.OwnerLines
		row[openRewriteUnmeasuredField] = pr.UnmeasuredCommits
		rows = append(rows, row)
	}
	return rows
}

// openRewriteOf reads one stored PR, repo supplying the field it was kept under.
func openRewriteOf(repo string, row map[string]any) dispatcher.OpenRewrite {
	pr, _ := row[openRewritePRField].(int64)
	var out dispatcher.OpenRewrite
	out.Repo = repo
	out.PR = int(pr)
	out.Title = str(row, openRewriteTitleField)
	out.URL = str(row, openRewriteURLField)
	out.HeadSHA = str(row, openRewriteHeadSHAField)
	out.OpenedAt, _ = row[openRewriteOpenedAtField].(time.Time)
	out.AgentLines, _ = row[openRewriteAgentField].(int64)
	out.OwnerLines, _ = row[openRewriteOwnerField].(int64)
	out.UnmeasuredCommits, _ = row[openRewriteUnmeasuredField].(int64)
	return out
}

// trimOpenRewrites keeps at most OpenRewritesKept PRs across every repository's
// field, dropping first those the reader returns first: opened earliest, then by
// repository and number. A repository keeps its field with whatever of its PRs
// survived, so its read time is not lost.
func trimOpenRewrites(row map[string]any) map[string]any {
	type entry struct {
		key    string
		pr     map[string]any
		ranked dispatcher.OpenRewrite
	}
	var entries []entry
	for key, raw := range row {
		field, _ := raw.(map[string]any)
		list, _ := field[openRewritesPRsField].([]any)
		for _, item := range list {
			pr, _ := item.(map[string]any)
			entries = append(entries, entry{key: key, pr: pr, ranked: openRewriteOf(repoOfDocKey(key), pr)})
		}
	}
	if len(entries) <= dispatcher.OpenRewritesKept {
		return row
	}
	sort.SliceStable(entries, func(i, j int) bool {
		return openRewriteBefore(entries[i].ranked, entries[j].ranked)
	})
	kept := entries[len(entries)-dispatcher.OpenRewritesKept:]
	fields := make(map[string]map[string]any, len(row))
	for key, raw := range row {
		field, _ := raw.(map[string]any)
		f := map[string]any{}
		f[openRewritesReadAtField] = field[openRewritesReadAtField]
		f[openRewritesPRsField] = []any{}
		fields[key] = f
	}
	for _, e := range kept {
		fields[e.key][openRewritesPRsField] = append(fields[e.key][openRewritesPRsField].([]any), e.pr)
	}
	out := make(map[string]any, len(fields))
	for key, field := range fields {
		out[key] = field
	}
	return out
}
