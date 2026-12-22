package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/firestore"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
)

// openRewritesOver returns OpenRewrites over the emulator with no document, and
// removes the document afterwards: one record serves every repository, so a
// test's own fields are cleared with it.
func openRewritesOver(t *testing.T) (*OpenRewrites, *firestore.Client) {
	t.Helper()
	_, client := queue(t)
	doc := client.Collection(settingsCollection).Doc(openRewritesDocID)
	_, _ = doc.Delete(context.Background())
	t.Cleanup(func() { _, _ = doc.Delete(context.Background()) })
	return NewOpenRewrites(client), client
}

// openRewrite is one open PR of repo, opened at base+minutes and measured at
// lines.
func openRewrite(repo string, number int, opened time.Time, lines int64) dispatcher.OpenRewrite {
	var pr dispatcher.OpenRewrite
	pr.Repo = repo
	pr.PR = number
	pr.Title = fmt.Sprintf("PR %d of %s", number, repo)
	pr.URL = fmt.Sprintf("https://github.com/%s/pull/%d", repo, number)
	pr.OpenedAt = opened
	pr.HeadSHA = fmt.Sprintf("sha-%d", number)
	pr.AgentLines = lines
	pr.OwnerLines = 2
	return pr
}

// openRewriteFieldAt is one repository's field of the record, read at at.
func openRewriteFieldAt(at time.Time, prs ...dispatcher.OpenRewrite) dispatcher.OpenRewriteField {
	return dispatcher.OpenRewriteField{ReadAt: at, PRs: prs}
}

// The document is the contract the serving ticket reads: one dispatch document,
// one field per repository keyed with #, and one row per PR with the names
// below.
func TestOpenRewritesStoresTheDocumentTheServingTicketReads(t *testing.T) {
	o, client := openRewritesOver(t)
	ctx := context.Background()
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if err := o.Record(ctx, "octo/alpha", openRewriteFieldAt(base, openRewrite("octo/alpha", 1, base, 10))); err != nil {
		t.Fatal(err)
	}
	if err := o.Record(ctx, "octo/beta", openRewriteFieldAt(base, openRewrite("octo/beta", 2, base.Add(time.Minute), 4))); err != nil {
		t.Fatal(err)
	}
	got, err := o.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("read %+v, want both repositories' entries", got)
	}
	if got[0].Repo != "octo/alpha" || got[0].PR != 1 || got[1].Repo != "octo/beta" || got[1].PR != 2 {
		t.Fatalf("read %+v, want each repository's own PR, oldest first", got)
	}
	snap, err := client.Collection(settingsCollection).Doc(openRewritesDocID).Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	field, ok := snap.Data()["octo#alpha"].(map[string]any)
	if !ok {
		t.Fatalf("stored %v, want the repository keyed as octo#alpha", snap.Data())
	}
	if _, ok := field["read_at"].(time.Time); !ok {
		t.Fatalf("field = %v, want its read_at", field)
	}
	list, _ := field["prs"].([]any)
	if len(list) != 1 {
		t.Fatalf("field = %v, want its one PR under prs", field)
	}
	pr, _ := list[0].(map[string]any)
	for _, key := range []string{"pr", "title", "url", "opened_at", "head_sha", "agent_lines", "owner_lines", "unmeasured_commits"} {
		if _, ok := pr[key]; !ok {
			t.Fatalf("stored PR = %v, want %s beside the fields it is measured with", pr, key)
		}
	}
}

// A repository's write replaces its own field whole, so a PR closed since the
// last read of it is gone, while the other repository's field is untouched.
func TestOpenRewritesReplacesOnlyItsOwnRepositorysField(t *testing.T) {
	o, _ := openRewritesOver(t)
	ctx := context.Background()
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if err := o.Record(ctx, "octo/alpha", openRewriteFieldAt(base,
		openRewrite("octo/alpha", 1, base, 10),
		openRewrite("octo/alpha", 2, base.Add(time.Minute), 6),
	)); err != nil {
		t.Fatal(err)
	}
	if err := o.Record(ctx, "octo/beta", openRewriteFieldAt(base,
		openRewrite("octo/beta", 3, base, 4),
	)); err != nil {
		t.Fatal(err)
	}
	// PR 1 of alpha closed since the last read of that repository.
	if err := o.Record(ctx, "octo/alpha", openRewriteFieldAt(base.Add(2*time.Minute),
		openRewrite("octo/alpha", 2, base.Add(time.Minute), 7),
	)); err != nil {
		t.Fatal(err)
	}
	got, err := o.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("read %+v, want alpha's remaining PR and beta's", got)
	}
	if got[0].Repo != "octo/beta" || got[0].PR != 3 || got[1].Repo != "octo/alpha" || got[1].PR != 2 {
		t.Fatalf("read %+v, want the closed PR gone and the other repository kept", got)
	}
}

// A document missing entirely is no kept PR, not an error.
func TestOpenRewritesReadsNothingWhenTheDocumentIsMissing(t *testing.T) {
	o, _ := openRewritesOver(t)
	got, err := o.Read(context.Background())
	if err != nil || len(got) != 0 {
		t.Fatalf("Read = %+v, %v, want no PR and no error", got, err)
	}
}

// The record keeps at most OpenRewritesKept PRs across every repository, the
// oldest opened dropped first, and the reader returns them oldest first with
// their repository and their titles cut as a merged PR's are.
func TestOpenRewritesKeepsTheNewestTwentyAcrossRepositories(t *testing.T) {
	o, _ := openRewritesOver(t)
	ctx := context.Background()
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	var alpha, beta []dispatcher.OpenRewrite
	for i := 1; i <= 25; i++ {
		// Beta's PRs open first, so a trim that sorts by repository key instead
		// of opening time would drop alpha's instead of beta's oldest five.
		repo := "octo/beta"
		if i > 12 {
			repo = "octo/alpha"
		}
		pr := openRewrite(repo, i, base.Add(time.Duration(i)*time.Minute), int64(i))
		pr.Title = strings.Repeat("t", 300) + fmt.Sprint(i)
		if repo == "octo/alpha" {
			alpha = append(alpha, pr)
		} else {
			beta = append(beta, pr)
		}
	}
	if err := o.Record(ctx, "octo/alpha", openRewriteFieldAt(base, alpha...)); err != nil {
		t.Fatal(err)
	}
	if err := o.Record(ctx, "octo/beta", openRewriteFieldAt(base, beta...)); err != nil {
		t.Fatal(err)
	}
	got, err := o.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != dispatcher.OpenRewritesKept {
		t.Fatalf("read %d PRs, want %d", len(got), dispatcher.OpenRewritesKept)
	}
	if got[0].Repo != "octo/beta" || got[0].PR != 6 {
		t.Fatalf("oldest kept = %+v, want beta's PR 6: the five opened before it were dropped", got[0])
	}
	last := got[len(got)-1]
	if last.Repo != "octo/alpha" || last.PR != 25 {
		t.Fatalf("newest kept = %+v, want alpha's PR 25", last)
	}
	for _, pr := range got {
		if pr.Repo == "" {
			t.Fatalf("read %+v, want every PR naming its repository", pr)
		}
		if len(pr.Title) > prTitleLimit {
			t.Fatalf("title is %d bytes, want it cut to %d", len(pr.Title), prTitleLimit)
		}
	}
}

// The record keeps the read time of each repository's field, so a reader can
// tell how old the entries are.
func TestOpenRewritesReadsEachRepositorysReadTime(t *testing.T) {
	o, _ := openRewritesOver(t)
	ctx := context.Background()
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	alphaAt, betaAt := base, base.Add(5*time.Minute)
	if err := o.Record(ctx, "octo/alpha", openRewriteFieldAt(alphaAt,
		openRewrite("octo/alpha", 1, base, 10),
	)); err != nil {
		t.Fatal(err)
	}
	if err := o.Record(ctx, "octo/beta", openRewriteFieldAt(betaAt,
		openRewrite("octo/beta", 2, base.Add(time.Minute), 4),
	)); err != nil {
		t.Fatal(err)
	}
	fields, err := o.Fields(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(fields) != 2 {
		t.Fatalf("fields = %+v, want one per repository", fields)
	}
	for repo, want := range map[string]time.Time{"octo/alpha": alphaAt, "octo/beta": betaAt} {
		field, ok := fields[repo]
		if !ok {
			t.Fatalf("fields = %+v, want %s's field", fields, repo)
		}
		if !field.ReadAt.Equal(want) {
			t.Fatalf("%s read at %v, want %v", repo, field.ReadAt, want)
		}
		if len(field.PRs) != 1 {
			t.Fatalf("%s holds %+v, want its one PR", repo, field.PRs)
		}
	}
}

// The oldest opened PR comes first even when a later repository opened first:
// repository order alone would read them the wrong way round.
func TestOpenRewritesOrderOldestFirstAcrossRepositories(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	got := []dispatcher.OpenRewrite{
		openRewrite("octo/alpha", 1, base.Add(time.Minute), 1),
		openRewrite("octo/beta", 9, base, 1),
	}
	orderOpenRewrites(got)
	if got[0].Repo != "octo/beta" || got[0].PR != 9 || got[1].Repo != "octo/alpha" {
		t.Fatalf("ordered %+v, want beta's earlier PR before alpha's", got)
	}
}

// PRs opened at the same moment are ordered by repository, so the order does
// not depend on their numbers alone.
func TestOpenRewritesOrderATieByRepository(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	got := []dispatcher.OpenRewrite{
		openRewrite("octo/beta", 1, base, 1),
		openRewrite("octo/alpha", 9, base, 1),
	}
	orderOpenRewrites(got)
	if got[0].Repo != "octo/alpha" || got[0].PR != 9 || got[1].Repo != "octo/beta" {
		t.Fatalf("ordered %+v, want alpha's PR first on the tie", got)
	}
}

// errOpenRewrites marks a document read or write a test makes fail.
var errOpenRewrites = errors.New("the open rewrite document is unreachable")

// openRewritesWithOps returns the record over the document operations given,
// so a failed read or write is exercised without the emulator.
func openRewritesWithOps(get func(context.Context) (map[string]any, error), write func(context.Context, func(map[string]any) map[string]any) error) *OpenRewrites {
	return &OpenRewrites{ops: openRewriteOps{get: get, write: write}}
}

func TestOpenRewritesReadFailsWhenTheDocumentCannotBeRead(t *testing.T) {
	o := openRewritesWithOps(func(context.Context) (map[string]any, error) { return nil, errOpenRewrites }, nil)
	if _, err := o.Fields(context.Background()); !errors.Is(err, errOpenRewrites) {
		t.Fatalf("Fields err = %v, want the read's failure", err)
	}
	if _, err := o.Read(context.Background()); !errors.Is(err, errOpenRewrites) {
		t.Fatalf("Read err = %v, want the read's failure", err)
	}
}

func TestOpenRewritesFieldsTreatsNoDocumentAsNoFields(t *testing.T) {
	o := openRewritesWithOps(func(context.Context) (map[string]any, error) { return nil, nil }, nil)
	fields, err := o.Fields(context.Background())
	if err != nil || len(fields) != 0 {
		t.Fatalf("Fields = %+v, %v, want no field and no error", fields, err)
	}
}

func TestOpenRewritesRecordFailsWhenTheDocumentCannotBeWritten(t *testing.T) {
	o := openRewritesWithOps(nil, func(context.Context, func(map[string]any) map[string]any) error {
		return errOpenRewrites
	})
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	err := o.Record(context.Background(), "octo/alpha", openRewriteFieldAt(base, openRewrite("octo/alpha", 1, base, 10)))
	if !errors.Is(err, errOpenRewrites) {
		t.Fatalf("err = %v, want the write's failure", err)
	}
}

// openRewritesRawField is one repository's field of the stored document, as the
// writer encodes it.
func openRewritesRawField(readAt time.Time, prs ...dispatcher.OpenRewrite) map[string]any {
	return map[string]any{"read_at": readAt, "prs": openRewriteRows(prs)}
}

// A record already within the cap is written unchanged, so no entry is lost to
// the trim.
func TestTrimOpenRewritesKeepsARecordWithinTheCap(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	row := map[string]any{
		"octo#alpha": openRewritesRawField(base, openRewrite("octo/alpha", 1, base, 10)),
		"octo#beta":  openRewritesRawField(base, openRewrite("octo/beta", 2, base.Add(time.Minute), 4)),
	}
	got := trimOpenRewrites(row)
	for _, key := range []string{"octo#alpha", "octo#beta"} {
		field, ok := got[key].(map[string]any)
		if !ok {
			t.Fatalf("trimmed %v, want %s kept", got, key)
		}
		list, _ := field["prs"].([]any)
		if len(list) != 1 {
			t.Fatalf("%s holds %v, want its one PR", key, field["prs"])
		}
		if _, ok := field["read_at"]; !ok {
			t.Fatalf("%s = %v, want its read_at", key, field)
		}
	}
}

// Beyond the cap the oldest opened PRs are dropped, across repositories.
func TestTrimOpenRewritesDropsTheOldestOpenedBeyondTheCap(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	var alpha, beta []dispatcher.OpenRewrite
	for i := 1; i <= 25; i++ {
		// Beta's PRs open first, so a trim that sorts by repository key rather
		// than opening time drops alpha's instead of beta's oldest five.
		repo := "octo/beta"
		if i > 12 {
			repo = "octo/alpha"
		}
		pr := openRewrite(repo, i, base.Add(time.Duration(i)*time.Minute), int64(i))
		if repo == "octo/alpha" {
			alpha = append(alpha, pr)
		} else {
			beta = append(beta, pr)
		}
	}
	row := map[string]any{
		"octo#alpha": openRewritesRawField(base, alpha...),
		"octo#beta":  openRewritesRawField(base, beta...),
	}
	got := trimOpenRewrites(row)
	var kept []int64
	for _, raw := range got {
		field, _ := raw.(map[string]any)
		list, _ := field["prs"].([]any)
		for _, item := range list {
			pr, _ := item.(map[string]any)
			n, _ := pr["pr"].(int64)
			kept = append(kept, n)
		}
	}
	if len(kept) != dispatcher.OpenRewritesKept {
		t.Fatalf("kept %v, want %d PRs", kept, dispatcher.OpenRewritesKept)
	}
	if slices.Contains(kept, int64(1)) || !slices.Contains(kept, int64(25)) {
		t.Fatalf("kept %v, want the five opened before PR 6 dropped", kept)
	}
}

// memoryDoc is the record's document in memory, written as a Firestore
// transaction writes it: a write whose snapshot another write committed over is
// retried on the newer row.
type memoryDoc struct {
	mu      sync.Mutex
	row     map[string]any
	version int
}

// pauseKey carries a func a write calls once, between its first read of the row
// and its commit, so a test can commit another write in that gap.
type pauseKey struct{}

func (m *memoryDoc) record() *OpenRewrites {
	get := func(context.Context) (map[string]any, error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		return maps.Clone(m.row), nil
	}
	write := func(ctx context.Context, mutate func(map[string]any) map[string]any) error {
		pause, _ := ctx.Value(pauseKey{}).(func())
		for {
			m.mu.Lock()
			row, version := maps.Clone(m.row), m.version
			m.mu.Unlock()
			if row == nil {
				row = map[string]any{}
			}
			if pause != nil {
				pause()
				pause = nil
			}
			next := mutate(row)
			m.mu.Lock()
			if m.version == version {
				m.row, m.version = next, version+1
				m.mu.Unlock()
				return nil
			}
			m.mu.Unlock()
		}
	}
	return openRewritesWithOps(get, write)
}

// Two repositories written at once keep both their fields: beta's write commits
// between alpha's read and alpha's commit, and alpha's retry keeps it.
func TestOpenRewritesKeepsBothRepositoriesWrittenAtOnce(t *testing.T) {
	doc := &memoryDoc{}
	o := doc.record()
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	alphaRead, betaDone := make(chan struct{}), make(chan struct{})
	alphaCtx := context.WithValue(context.Background(), pauseKey{}, func() {
		close(alphaRead)
		<-betaDone
	})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs <- o.Record(alphaCtx, "octo/alpha", openRewriteFieldAt(base, openRewrite("octo/alpha", 1, base, 10)))
	}()
	go func() {
		defer wg.Done()
		defer close(betaDone)
		<-alphaRead
		errs <- o.Record(context.Background(), "octo/beta", openRewriteFieldAt(base, openRewrite("octo/beta", 2, base.Add(time.Minute), 4)))
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := o.Read(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Repo != "octo/alpha" || got[1].Repo != "octo/beta" {
		t.Fatalf("read %+v, want both repositories' entries", got)
	}
}

// Of two overlapping polls, the one whose listing is older writes last: the
// newer listing stays, and one at the same or a later read time replaces it.
func TestOpenRewritesKeepsAFieldReadLaterThanTheWrite(t *testing.T) {
	o := (&memoryDoc{}).record()
	ctx := context.Background()
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	newer, older := base.Add(5*time.Minute), base
	if err := o.Record(ctx, "octo/alpha", openRewriteFieldAt(newer, openRewrite("octo/alpha", 2, base, 8))); err != nil {
		t.Fatal(err)
	}
	if err := o.Record(ctx, "octo/alpha", openRewriteFieldAt(older, openRewrite("octo/alpha", 1, base, 3))); err != nil {
		t.Fatal(err)
	}
	fields, err := o.Fields(ctx)
	if err != nil {
		t.Fatal(err)
	}
	field := fields["octo/alpha"]
	if !field.ReadAt.Equal(newer) || len(field.PRs) != 1 || field.PRs[0].PR != 2 {
		t.Fatalf("field = %+v, want the newer listing kept", field)
	}
	// A write at the same read time, a retry of that listing, replaces it.
	if err := o.Record(ctx, "octo/alpha", openRewriteFieldAt(newer, openRewrite("octo/alpha", 4, base, 8))); err != nil {
		t.Fatal(err)
	}
	if fields, err = o.Fields(ctx); err != nil {
		t.Fatal(err)
	}
	if field := fields["octo/alpha"]; len(field.PRs) != 1 || field.PRs[0].PR != 4 {
		t.Fatalf("field = %+v, want a write at the same read time to replace it", field)
	}
	latest := base.Add(10 * time.Minute)
	if err := o.Record(ctx, "octo/alpha", openRewriteFieldAt(latest, openRewrite("octo/alpha", 3, base, 1))); err != nil {
		t.Fatal(err)
	}
	fields, err = o.Fields(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if field := fields["octo/alpha"]; !field.ReadAt.Equal(latest) || len(field.PRs) != 1 || field.PRs[0].PR != 3 {
		t.Fatalf("field = %+v, want the latest listing to replace it", field)
	}
}

// PRs opened at one moment are dropped in the reader's order: by repository
// name, not its # key, then by number, not by where the list holds them.
func TestTrimOpenRewritesDropsATieInTheReadersOrder(t *testing.T) {
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	// "octo-a/b" sorts before "octo/a", while its key "octo-a#b" sorts after
	// "octo#a"; its list holds the highest number first.
	var dashed, plain []dispatcher.OpenRewrite
	for n := 10; n >= 1; n-- {
		dashed = append(dashed, openRewrite("octo-a/b", n, base, 1))
	}
	for n := 1; n <= 11; n++ {
		plain = append(plain, openRewrite("octo/a", n, base, 1))
	}
	row := map[string]any{
		"octo-a#b": openRewritesRawField(base, dashed...),
		"octo#a":   openRewritesRawField(base, plain...),
	}
	got := trimOpenRewrites(row)
	field, _ := got["octo-a#b"].(map[string]any)
	list, _ := field["prs"].([]any)
	var kept []int64
	for _, item := range list {
		pr, _ := item.(map[string]any)
		n, _ := pr["pr"].(int64)
		kept = append(kept, n)
	}
	if len(kept) != 9 || slices.Contains(kept, int64(1)) {
		t.Fatalf("octo-a/b kept %v, want only its PR 1 dropped", kept)
	}
	plainField, _ := got["octo#a"].(map[string]any)
	if plainList, _ := plainField["prs"].([]any); len(plainList) != 11 {
		t.Fatalf("octo/a kept %d PRs, want all 11", len(plainList))
	}
}

// A prune drops the field of every repository the allowlist no longer names and
// keeps every one it names, however old that field's read.
func TestOpenRewritesPruneDropsTheRepositoriesNoLongerListed(t *testing.T) {
	o := (&memoryDoc{}).record()
	ctx := context.Background()
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	for _, repo := range []string{"octo/alpha", "octo/beta", "octo/gone"} {
		if err := o.Record(ctx, repo, openRewriteFieldAt(base, openRewrite(repo, 1, base, 1))); err != nil {
			t.Fatal(err)
		}
	}
	if err := o.Prune(ctx, []string{"octo/alpha", "octo/beta"}); err != nil {
		t.Fatal(err)
	}
	fields, err := o.Fields(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(fields) != 2 || len(fields["octo/alpha"].PRs) != 1 || len(fields["octo/beta"].PRs) != 1 {
		t.Fatalf("fields = %+v, want only the listed repositories kept whole", fields)
	}
}

// An empty allowlist drops nothing, since an allowlist that could not be read
// reaches the prune as empty too.
func TestOpenRewritesPruneKeepsEverythingForAnEmptyAllowlist(t *testing.T) {
	doc := &memoryDoc{}
	o := doc.record()
	ctx := context.Background()
	base := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	if err := o.Record(ctx, "octo/alpha", openRewriteFieldAt(base, openRewrite("octo/alpha", 1, base, 1))); err != nil {
		t.Fatal(err)
	}
	if err := o.Prune(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if fields, err := o.Fields(ctx); err != nil || len(fields["octo/alpha"].PRs) != 1 {
		t.Fatalf("fields = %+v, %v, want the record left whole", fields, err)
	}
	if doc.version != 1 {
		t.Fatalf("document written %d times, want the empty prune to write nothing", doc.version)
	}
}

func TestOpenRewritesPruneFailsWhenTheDocumentCannotBeWritten(t *testing.T) {
	o := openRewritesWithOps(nil, func(context.Context, func(map[string]any) map[string]any) error {
		return errOpenRewrites
	})
	if err := o.Prune(context.Background(), []string{"octo/alpha"}); !errors.Is(err, errOpenRewrites) {
		t.Fatalf("err = %v, want the write's failure", err)
	}
}
