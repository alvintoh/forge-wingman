package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/store"
)

// TestAutonomyRefusesAWriteMethod asserts the autonomy endpoint refuses every
// method that could set anything: the surface has no such route, and the switch
// is set through its own endpoint (AC5).
func TestAutonomyRefusesAWriteMethod(t *testing.T) {
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), Measured: &stubMeasured{}})

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, "/api/autonomy", strings.NewReader(`{}`)))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s = %d, want %d", method, rec.Code, http.StatusMethodNotAllowed)
		}
	}
}

// TestAutonomyWithoutAStoreIsUnavailable asserts a local run with no store
// answers 503 rather than figures nobody could read.
func TestAutonomyWithoutAStoreIsUnavailable(t *testing.T) {
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger()})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/autonomy", nil))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

// TestAutonomyWithoutAStoreIsUnavailableWhateverTheRepo asserts a missing store
// is answered before the repo parameter is judged.
func TestAutonomyWithoutAStoreIsUnavailableWhateverTheRepo(t *testing.T) {
	if rec := serveAutonomy(nil, nil, "/api/autonomy?repo=widget"); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

// TestAutonomyReportsAStoreItCannotRead asserts a failed read is a 500 with the
// failure reported, not figures nobody could read.
func TestAutonomyReportsAStoreItCannotRead(t *testing.T) {
	var log strings.Builder
	reader := &stubMeasured{err: errors.New("firestore unreachable")}
	mux := newMux(Deps{
		SPA:      fstest.MapFS{},
		Logger:   slog.New(slog.NewTextHandler(&log, nil)),
		Measured: reader,
	})

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/autonomy", nil))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	if !strings.Contains(log.String(), "autonomyNotRead") {
		t.Fatalf("log = %q, want the failed read reported", log.String())
	}
}

// TestAutonomyAsksForTheMeasuredCap asserts the endpoint reads the measured
// merges under the cap the figures are drawn from, never the whole collection.
func TestAutonomyAsksForTheMeasuredCap(t *testing.T) {
	reader := &stubMeasured{}
	getAutonomy(t, reader)
	if reader.limit != measuredShown {
		t.Errorf("limit asked = %d, want %d", reader.limit, measuredShown)
	}
}

// twoRepositories is 24 measured merges, newest first, alternating between two
// repositories: octo/scratch rewrites 5 of every 100 agent lines and octo/other
// 100, so the merges pool to 52.5% and scratch alone reads 5.0%.
func twoRepositories() []dispatcher.Sample {
	return repositoriesMerges(24)
}

// repositoriesMerges is n measured merges as twoRepositories builds them, the
// same alternating repositories and rewrite shares.
func repositoriesMerges(n int) []dispatcher.Sample {
	merges := make([]dispatcher.Sample, 0, n)
	for i := range n {
		merge := dispatcher.Sample{
			Run: fmt.Sprintf("run-%d", i), Repo: "octo/scratch", Size: "M", PR: 200 - i,
			MergedAt:   measuredAt().Add(-time.Duration(i) * time.Hour),
			MergedBy:   "alvintoh",
			BuildModel: "p/a",
			Rewrite:    dispatcher.Rewrite{AgentLines: 100, OwnerLines: 5},
		}
		if i%2 == 1 {
			merge.Repo, merge.Size, merge.BuildModel = "octo/other", "S", "p/b"
			merge.OwnerLines = 100
		}
		merges = append(merges, merge)
	}
	return merges
}

// autoMergeOn is settings with the switch and one repository's choice on.
func autoMergeOn() *stubAutoMerge {
	return &stubAutoMerge{enabled: true, repositories: map[string]bool{"octo/scratch": true}}
}

// autonomyBody serves target over merges with the auto-merge switch on and
// returns the body of the 200 it answers.
func autonomyBody(t *testing.T, merges []dispatcher.Sample, target string) string {
	t.Helper()
	return getAutonomyAt(t, &stubMeasured{merges: merges}, autoMergeOn(), target).Body.String()
}

// autonomyBlocks is the two blocks of an autonomy answer as served.
type autonomyBlocks struct {
	AutoMerge json.RawMessage `json:"auto_merge"`
	Rewrite   json.RawMessage `json:"rewrite"`
}

func blocksOf(t *testing.T, body string) autonomyBlocks {
	t.Helper()
	var blocks autonomyBlocks
	if err := json.Unmarshal([]byte(body), &blocks); err != nil {
		t.Fatal(err)
	}
	return blocks
}

// TestAutonomyWithoutARepoIsTheWholeAnswer asserts a request naming no repository
// is answered as it was before one could be named: the figures of every merge,
// whatever else the query carries, and the same answer a scoped request gives
// when its repository is the only one.
func TestAutonomyWithoutARepoIsTheWholeAnswer(t *testing.T) {
	merges := twoRepositories()
	var want strings.Builder
	if err := json.NewEncoder(&want).Encode(autonomyResponse{
		AutoMerge:         renderAutoMerge(merges, store.AutoMergeSetting{Enabled: true, Repositories: map[string]bool{"octo/scratch": true}}, nil),
		AutoMergeProjects: []projectAutoMerge{{Repository: "octo/scratch", Effective: true, Reason: "on"}},
		Rewrite:           renderRewrite(merges, nil),
	}); err != nil {
		t.Fatal(err)
	}

	for _, target := range []string{"/api/autonomy", "/api/autonomy?utm=x"} {
		if got := autonomyBody(t, merges, target); got != want.String() {
			t.Errorf("%s = %s, want the figures of every merge %s", target, got, want.String())
		}
	}

	single := twoRepositories()
	for i := range single {
		single[i].Repo = "octo/scratch"
	}
	scoped, whole := blocksOf(t, autonomyBody(t, single, "/api/autonomy?repo=octo/scratch")), blocksOf(t, autonomyBody(t, single, "/api/autonomy"))
	if !bytes.Equal(scoped.AutoMerge, whole.AutoMerge) || !bytes.Equal(scoped.Rewrite, whole.Rewrite) {
		t.Errorf("scoped = %s %s, want the whole answer %s %s", scoped.AutoMerge, scoped.Rewrite, whole.AutoMerge, whole.Rewrite)
	}
	scopedKeys, wholeKeys := keysOf(t, autonomyBody(t, single, "/api/autonomy?repo=octo/scratch")), keysOf(t, autonomyBody(t, single, "/api/autonomy"))
	if want := append(slices.Clone(wholeKeys), "repo_rate"); !slices.Equal(scopedKeys, slices.Sorted(slices.Values(want))) {
		t.Errorf("scoped keys = %v, want the whole answer's %v plus repo_rate", scopedKeys, wholeKeys)
	}
}

// keysOf returns an answer's top-level keys, sorted.
func keysOf(t *testing.T, body string) []string {
	t.Helper()
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &top); err != nil {
		t.Fatal(err)
	}
	return slices.Sorted(maps.Keys(top))
}

// TestAutonomyScopedAnswerServesTheRepositorysOwnRate asserts a repo parameter
// adds that repository's rate over its own trailing thirty merges, read by the
// pooled rate's rule and matched without regard to case, and that an answer
// naming no repository carries no such rate.
func TestAutonomyScopedAnswerServesTheRepositorysOwnRate(t *testing.T) {
	tests := []struct {
		name   string
		merges []dispatcher.Sample
		target string
		want   string
	}{
		{"within the guideline", repositoriesMerges(64), "/api/autonomy?repo=octo/scratch",
			`{"rate_value":"5.0%","window":30,"rate_reason":"on"}`},
		{"above the guideline, in another case", repositoriesMerges(64), "/api/autonomy?repo=OCTO/Other",
			`{"rate_value":"100.0%","window":30,"rate_reason":"above-guideline"}`},
		{"fewer merges than the window", twoRepositories(), "/api/autonomy?repo=octo/scratch",
			`{"rate_value":"5.0%","window":30,"rate_reason":"too-few-measured"}`},
		{"a repository with no merge", repositoriesMerges(64), "/api/autonomy?repo=octo/missing",
			`{"rate_value":"0.0%","window":30,"rate_reason":"too-few-measured"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var body struct {
				RepoRate json.RawMessage `json:"repo_rate"`
			}
			if err := json.Unmarshal([]byte(autonomyBody(t, tt.merges, tt.target)), &body); err != nil {
				t.Fatal(err)
			}
			if got := string(body.RepoRate); got != tt.want {
				t.Errorf("repo_rate = %s, want %s", got, tt.want)
			}
		})
	}

	var whole map[string]json.RawMessage
	if err := json.Unmarshal([]byte(autonomyBody(t, repositoriesMerges(64), "/api/autonomy")), &whole); err != nil {
		t.Fatal(err)
	}
	if got, want := slices.Sorted(maps.Keys(whole)), []string{"auto_merge", "auto_merge_projects", "rewrite"}; !slices.Equal(got, want) {
		t.Errorf("keys = %v, want %v: no repository, no repository rate", got, want)
	}
}

// scopedFigures is the rewrite figures of a scoped answer that the scoping tests
// read, the tiles and series kept as served.
type scopedFigures struct {
	Tiles  json.RawMessage `json:"tiles"`
	Series json.RawMessage `json:"series"`
	PRs    []struct {
		PR   int    `json:"pr"`
		Repo string `json:"repo"`
	} `json:"prs"`
	BySize []struct {
		Size string `json:"size"`
		PRs  int    `json:"prs"`
	} `json:"by_size"`
	ByModel struct {
		Build []struct {
			Model string `json:"model"`
			PRs   int    `json:"prs"`
		} `json:"build"`
	} `json:"by_model"`
	ByRepo []repoFigures `json:"by_repo"`
}

// repoFigures is one by_repo row, its tiles and series kept as served.
type repoFigures struct {
	Repo   string          `json:"repo"`
	Tiles  json.RawMessage `json:"tiles"`
	Series json.RawMessage `json:"series"`
}

func figuresOf(t *testing.T, body string) scopedFigures {
	t.Helper()
	var figures scopedFigures
	if err := json.Unmarshal(blocksOf(t, body).Rewrite, &figures); err != nil {
		t.Fatal(err)
	}
	return figures
}

// TestAutonomyScopedToARepositoryServesItsOwnFigures asserts a repo parameter
// computes every rewrite figure over that repository's merges alone, its tiles
// and series the ones its by_repo row carries in the whole answer, from the same
// read.
func TestAutonomyScopedToARepositoryServesItsOwnFigures(t *testing.T) {
	reader := &stubMeasured{merges: repositoriesMerges(64)}
	rec := getAutonomyAt(t, reader, autoMergeOn(), "/api/autonomy?repo=octo/scratch")
	if reader.limit != measuredShown {
		t.Errorf("limit asked = %d, want %d", reader.limit, measuredShown)
	}
	figures := figuresOf(t, rec.Body.String())

	var tiles []struct {
		PRs        []int  `json:"prs"`
		Asked      int    `json:"asked"`
		AgentLines int64  `json:"agent_lines"`
		OwnerLines int64  `json:"owner_lines"`
		Rate       string `json:"rate"`
	}
	if err := json.Unmarshal(figures.Tiles, &tiles); err != nil {
		t.Fatal(err)
	}
	if len(tiles) != 3 || tiles[0].Asked != 30 || tiles[0].AgentLines != 3000 || tiles[0].OwnerLines != 150 || tiles[0].Rate != "5.0%" ||
		!slices.Equal(tiles[0].PRs, []int{200, 198, 196, 194, 192, 190, 188, 186, 184, 182, 180, 178, 176, 174, 172, 170, 168, 166, 164, 162, 160, 158, 156, 154, 152, 150, 148, 146, 144, 142}) {
		t.Errorf("tiles = %+v, want the trailing window over scratch's thirty newest merges alone", tiles)
	}

	// Thirty-two scratch merges fill three windows of thirty, oldest first.
	var series []struct {
		Repo string `json:"repo"`
		PR   int    `json:"pr"`
		Rate string `json:"rate"`
	}
	if err := json.Unmarshal(figures.Series, &series); err != nil {
		t.Fatal(err)
	}
	if len(series) != 3 || series[0].PR != 196 || series[1].PR != 198 || series[2].PR != 200 {
		t.Fatalf("series = %+v, want the three windows scratch's thirty-two merges fill", series)
	}
	for _, point := range series {
		if point.Repo != "octo/scratch" || point.Rate != "5.0%" {
			t.Errorf("point = %+v, want scratch's own pooled rate", point)
		}
	}

	if len(figures.PRs) != 32 {
		t.Fatalf("prs = %+v, want every one of scratch's thirty-two merges", figures.PRs)
	}
	for i, pr := range figures.PRs {
		if pr.Repo != "octo/scratch" || pr.PR != 200-2*i {
			t.Errorf("prs[%d] = %+v, want scratch's merges newest first", i, pr)
		}
	}

	sizes := map[string]int{}
	for _, row := range figures.BySize {
		sizes[row.Size] = row.PRs
	}
	if want := map[string]int{"S": 0, "M": 32, "L": 0, "unsized": 0}; !maps.Equal(sizes, want) {
		t.Errorf("by_size = %v, want scratch's thirty-two merges, all size M", sizes)
	}
	if build := figures.ByModel.Build; len(build) != 1 || build[0].Model != "a" || build[0].PRs != 32 {
		t.Errorf("by_model.build = %+v, want scratch's model alone", build)
	}

	if len(figures.ByRepo) != 1 || figures.ByRepo[0].Repo != "octo/scratch" {
		t.Fatalf("by_repo = %+v, want the one repository", figures.ByRepo)
	}
	whole := figuresOf(t, autonomyBody(t, repositoriesMerges(64), "/api/autonomy"))
	at := slices.IndexFunc(whole.ByRepo, func(row repoFigures) bool { return row.Repo == "octo/scratch" })
	if at < 0 {
		t.Fatalf("by_repo = %+v, want a scratch row in the whole answer", whole.ByRepo)
	}
	if row := whole.ByRepo[at]; !bytes.Equal(figures.Tiles, row.Tiles) || !bytes.Equal(figures.Series, row.Series) {
		t.Errorf("tiles = %s series = %s, want the scratch row of the whole answer: %s %s", figures.Tiles, figures.Series, row.Tiles, row.Series)
	}

	if upper := autonomyBody(t, repositoriesMerges(64), "/api/autonomy?repo=OCTO/Scratch"); upper != rec.Body.String() {
		t.Errorf("OCTO/Scratch = %s, want the answer octo/scratch gets %s", upper, rec.Body.String())
	}
}

// TestAutonomyScopedTilesCountASelfMergedPR asserts a repository's scoped
// trailing tile lists every merged PR of that repository, one that merged
// itself included, and none of the other repository's.
func TestAutonomyScopedTilesCountASelfMergedPR(t *testing.T) {
	merges := twoRepositories()
	merges[2].MergedBy = "wingman[bot]"
	var tiles []struct {
		PRs []int `json:"prs"`
	}
	if err := json.Unmarshal(figuresOf(t, autonomyBody(t, merges, "/api/autonomy?repo=octo/scratch")).Tiles, &tiles); err != nil {
		t.Fatal(err)
	}
	if len(tiles) == 0 || !slices.Equal(tiles[0].PRs, []int{200, 198, 196, 194, 192, 190, 188, 186, 184, 182, 180, 178}) {
		t.Fatalf("tiles = %+v, want scratch's twelve merges, the self-merged 198 among them", tiles)
	}
}

// TestAutonomyAnUnknownRepositoryServesTheEmptyShape asserts a repository with no
// measured merge is answered with the figures of no merges at all, a 200 and not
// an error.
func TestAutonomyAnUnknownRepositoryServesTheEmptyShape(t *testing.T) {
	empty := blocksOf(t, autonomyBody(t, nil, "/api/autonomy"))
	unknown := blocksOf(t, autonomyBody(t, twoRepositories(), "/api/autonomy?repo=octo/missing"))
	if !bytes.Equal(unknown.Rewrite, empty.Rewrite) {
		t.Errorf("rewrite = %s, want the empty shape %s", unknown.Rewrite, empty.Rewrite)
	}
}

// TestAutonomyScopedAnswerLeavesTheRatePooled asserts the rate's verdict is read
// over every merge whatever repository the figures are scoped to: the rate a
// scoped request reports is the rate the runner reports.
func TestAutonomyScopedAnswerLeavesTheRatePooled(t *testing.T) {
	pooled := blocksOf(t, autonomyBody(t, repositoriesMerges(64), "/api/autonomy")).AutoMerge
	var rate struct {
		RateValue  string `json:"rate_value"`
		RateReason string `json:"rate_reason"`
		Guideline  string `json:"guideline"`
	}
	if err := json.Unmarshal(pooled, &rate); err != nil {
		t.Fatal(err)
	}
	if rate.RateValue != "52.5%" || rate.RateReason != "above-guideline" || rate.Guideline != "20.0%" {
		t.Fatalf("auto_merge = %+v, want every merge of both repositories pooled", rate)
	}

	for _, repo := range []string{"octo/scratch", "octo/other", "octo/missing"} {
		scoped := blocksOf(t, autonomyBody(t, repositoriesMerges(64), "/api/autonomy?repo="+repo)).AutoMerge
		if !bytes.Equal(scoped, pooled) {
			t.Errorf("repo=%s auto_merge = %s, want the pooled verdict %s", repo, scoped, pooled)
		}
	}
}

// TestAutonomyRefusesAMalformedRepository asserts a repo parameter that is not
// exactly one owner/name repository within its length bound, or a query that
// does not parse, is a 400 saying which before the store is read, while a
// repository at the bound is served.
func TestAutonomyRefusesAMalformedRepository(t *testing.T) {
	const notOneRepo, noParse = "repo is not one owner/name repository", "the query does not parse"
	for _, tt := range []struct{ name, query, want string }{
		{"not owner/name", "repo=widget", notOneRepo},
		{"empty", "repo=", notOneRepo},
		{"a space inside", "repo=octo/a%20b", notOneRepo},
		{"a third part", "repo=octo/scratch/x", notOneRepo},
		{"a leading space", "repo=%20octo/scratch", notOneRepo},
		{"a broken escape", "repo=%zz", noParse},
		{"a broken escape in another parameter", "utm=%zz", noParse},
		{"repeated", "repo=a/b&repo=c/d", notOneRepo},
		{"one over the bound", "repo=octo/" + strings.Repeat("r", maxRepository+1-len("octo/")), notOneRepo},
		{"over the bound", "repo=octo/" + strings.Repeat("r", maxRepository), notOneRepo},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := &stubMeasured{merges: twoRepositories()}
			rec := serveAutonomy(reader, autoMergeOn(), "/api/autonomy?"+tt.query)
			if rec.Code != http.StatusBadRequest || strings.TrimSpace(rec.Body.String()) != tt.want {
				t.Errorf("answer = %d %q, want %d %q", rec.Code, rec.Body.String(), http.StatusBadRequest, tt.want)
			}
			if reader.limit != 0 {
				t.Errorf("limit asked = %d, want the store left unread", reader.limit)
			}
		})
	}

	atBound := "octo/" + strings.Repeat("r", maxRepository-len("octo/"))
	if rec := serveAutonomy(&stubMeasured{}, nil, "/api/autonomy?repo="+atBound); rec.Code != http.StatusOK {
		t.Errorf("a %d-character repository = %d, want %d", len(atBound), rec.Code, http.StatusOK)
	}
}

// ratedMerges is the window the rate is read over: thirty measured merges of
// one PR each, ownerPerPR of them rewritten.
func ratedMerges(at time.Time, ownerPerPR int64) []dispatcher.Sample {
	measured := make([]dispatcher.Sample, 0, dispatcher.TrailingPRs)
	for i := range dispatcher.TrailingPRs {
		measured = append(measured, dispatcher.Sample{
			PR: 140 - i, MergedAt: at.Add(-time.Duration(i) * time.Hour), MergedBy: "alvintoh",
			Rewrite: dispatcher.Rewrite{AgentLines: 1_000, OwnerLines: ownerPerPR},
		})
	}
	return measured
}

// TestAutonomyCountsThePRsThatMergedThemselvesInTheRate asserts the rate the
// view reports reads the newest thirty merges whoever merged them, and the figures
// drawn beside it list every measured merge.
func TestAutonomyCountsThePRsThatMergedThemselvesInTheRate(t *testing.T) {
	// The newest merged itself with a 900% rewrite; over it and the twenty-nine
	// human merges after it the rate is 9,000 owner lines over 30,000 agent lines.
	merges := append([]dispatcher.Sample{{
		PR: 150, MergedAt: measuredAt().Add(time.Hour), MergedBy: "wingman[bot]",
		Rewrite: dispatcher.Rewrite{AgentLines: 1_000, OwnerLines: 9_000},
	}}, ratedMerges(measuredAt(), 0)...)
	state := readAutoMerge(t, merges, autoMergeOn())
	if state["rate_value"] != "30.0%" || state["rate_reason"] != "above-guideline" {
		t.Fatalf("auto_merge = %v, want the self-merged PR counted in the rate", state)
	}
	var rewrite struct {
		PRs []map[string]any `json:"prs"`
	}
	if err := json.Unmarshal(blocksOf(t, autonomyBody(t, merges, "/api/autonomy")).Rewrite, &rewrite); err != nil {
		t.Fatal(err)
	}
	if len(rewrite.PRs) != 31 {
		t.Fatalf("rewrite PRs = %d, want every measured merge listed", len(rewrite.PRs))
	}
}

// readAutoMerge reads the auto-merge state through the autonomy endpoint, which
// is where the page reads it.
func readAutoMerge(t *testing.T, merges []dispatcher.Sample, switches AutoMergeStore) map[string]any {
	t.Helper()
	rec := getAutonomyAt(t, &stubMeasured{merges: merges}, switches, "/api/autonomy")
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	state, ok := body["auto_merge"].(map[string]any)
	if !ok {
		t.Fatalf("auto_merge = %v, want the switch and the rate", body["auto_merge"])
	}
	return state
}

// TestAutonomyReportsTheAutoMergeSettingsAndTheRatesVerdict asserts the autonomy
// view carries the owner's switch beside the rate's standing, with the fixed 20%
// guideline and the escape latch beside it (AC2, AC4, AC7).
func TestAutonomyReportsTheAutoMergeSettingsAndTheRatesVerdict(t *testing.T) {
	state := readAutoMerge(t, ratedMerges(measuredAt(), 98), autoMergeOn())

	want := []string{"effective", "escape_days", "escaped_by", "escaped_pr", "escaped_reason", "escaped_repo",
		"front_end_off", "guideline", "rate_reason", "rate_value", "reason", "switch_on", "window"}
	if got := slices.Sorted(maps.Keys(state)); !slices.Equal(got, want) {
		t.Fatalf("auto_merge keys = %v, want %v", got, want)
	}
	if state["switch_on"] != true || state["effective"] != true || state["reason"] != "on" {
		t.Errorf("auto_merge = %v, want the switch on and auto-merge effective", state)
	}
	if state["rate_value"] != "9.8%" || state["guideline"] != "20.0%" || state["window"] != 30.0 ||
		state["rate_reason"] != "on" {
		t.Errorf("auto_merge = %v, want the rate against the 20%% guideline", state)
	}
}

// TestAutonomyEffectiveIsTheOwnersSettings asserts the endpoint decides
// auto-merge from the switch, the repositories' choices and the escape latch alone: every rate the window
// can report is shown beside it and holds nothing (AC1, AC4).
func TestAutonomyEffectiveIsTheOwnersSettings(t *testing.T) {
	at := measuredAt()
	noAgentLines := make([]dispatcher.Sample, dispatcher.TrailingPRs)
	for i := range noAgentLines {
		noAgentLines[i] = dispatcher.Sample{PR: 140 - i, MergedAt: at.Add(-time.Duration(i) * time.Hour), MergedBy: "alvintoh"}
	}
	unreadable := errors.New("firestore unreachable")
	escaped := &stubAutoMerge{enabled: true, repositories: map[string]bool{"octo/scratch": true}, escaped: dispatcher.MergeEscape{Repo: "octo/scratch", PR: 341, Reason: dispatcher.EscapeReverted}}
	for name, tt := range map[string]struct {
		merges    []dispatcher.Sample
		switches  AutoMergeStore
		effective bool
		rateValue string
		rateState string
		reason    string
	}{
		"under the guideline":        {ratedMerges(at, 98), autoMergeOn(), true, "9.8%", "on", "on"},
		"exactly at the guideline":   {ratedMerges(at, 200), autoMergeOn(), true, "20.0%", "on", "on"},
		"above the guideline":        {ratedMerges(at, 250), autoMergeOn(), true, "25.0%", "above-guideline", "on"},
		"fewer than thirty measured": {ratedMerges(at, 0)[:29], autoMergeOn(), true, "0.0%", "too-few-measured", "on"},
		"no agent lines":             {noAgentLines, autoMergeOn(), true, "no agent lines", "no-agent-lines", "on"},
		"an escaped PR":              {ratedMerges(at, 0), escaped, false, "0.0%", "on", "escaped"},
		"the switch off with an escaped PR": {
			ratedMerges(at, 250),
			&stubAutoMerge{escaped: dispatcher.MergeEscape{Repo: "octo/scratch", PR: 341, Reason: dispatcher.EscapeReverted}},
			false, "25.0%", "above-guideline", "escaped",
		},
		"the switch off above the guideline":   {ratedMerges(at, 250), &stubAutoMerge{repositories: map[string]bool{"octo/scratch": true}}, false, "25.0%", "above-guideline", "switch-off"},
		"no repository's choice is on":         {ratedMerges(at, 98), &stubAutoMerge{enabled: true, repositories: map[string]bool{"octo/scratch": false}}, false, "9.8%", "on", "repository-off"},
		"the switch off with no repository on": {ratedMerges(at, 98), &stubAutoMerge{}, false, "9.8%", "on", "switch-off"},
		"a switch that cannot be read":         {ratedMerges(at, 250), &stubAutoMerge{enabled: true, repositories: map[string]bool{"octo/scratch": true}, readErr: unreadable}, false, "25.0%", "above-guideline", "switch-unread"},
	} {
		t.Run(name, func(t *testing.T) {
			state := readAutoMerge(t, tt.merges, tt.switches)
			if state["effective"] != tt.effective || state["rate_value"] != tt.rateValue ||
				state["rate_reason"] != tt.rateState || state["reason"] != tt.reason {
				t.Fatalf("auto_merge = %v, want effective %v, rate_value %q, rate_reason %q, reason %q",
					state, tt.effective, tt.rateValue, tt.rateState, tt.reason)
			}
		})
	}
}

// TestAutonomyNamesProjectsWhoseFrontEndChangesWait asserts the card's list
// names, in name order, only the projects whose front-end choice is off.
func TestAutonomyNamesProjectsWhoseFrontEndChangesWait(t *testing.T) {
	on := &stubAutoMerge{
		enabled:      true,
		repositories: map[string]bool{"octo/scratch": true},
		frontEnd:     map[string]bool{"octo/scratch": false, "octo/other": true, "acme/widgets": false},
	}
	state := readAutoMerge(t, ratedMerges(measuredAt(), 0), on)
	if got, want := state["front_end_off"], []any{"acme/widgets", "octo/scratch"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("front_end_off = %v, want %v", got, want)
	}
}

// TestAutonomyServesEachProjectsOwnAutoMerge asserts the endpoint serves each
// saved repository's own state whatever the others' choices are, that a hold on
// every repository is each one's reason too, and that one settings read serves
// them, with and without a repo parameter.
func TestAutonomyServesEachProjectsOwnAutoMerge(t *testing.T) {
	choices := map[string]bool{"octo/scratch": true, "acme/widgets": false}
	each := func(widgets, scratch string) string {
		return fmt.Sprintf(`[{"repository":"acme/widgets",%s},{"repository":"octo/scratch",%s}]`, widgets, scratch)
	}
	off := func(reason string) string { return `"effective":false,"reason":"` + reason + `"` }
	escape := dispatcher.MergeEscape{Repo: "octo/other", PR: 341, Reason: dispatcher.EscapeReverted}
	for name, tt := range map[string]struct {
		switches *stubAutoMerge
		want     string
	}{
		"the switch on":                     {&stubAutoMerge{enabled: true, repositories: choices}, each(off("repository-off"), `"effective":true,"reason":"on"`)},
		"the switch off":                    {&stubAutoMerge{repositories: choices}, each(off("switch-off"), off("switch-off"))},
		"an escaped PR":                     {&stubAutoMerge{enabled: true, repositories: choices, escaped: escape}, each(off("escaped"), off("escaped"))},
		"an escaped PR with the switch off": {&stubAutoMerge{repositories: choices, escaped: escape}, each(off("escaped"), off("escaped"))},
		"no saved choice":                   {&stubAutoMerge{enabled: true}, `[]`},
		"settings that cannot be read":      {&stubAutoMerge{enabled: true, repositories: choices, readErr: errors.New("firestore unreachable")}, `[]`},
	} {
		t.Run(name, func(t *testing.T) {
			for _, target := range []string{"/api/autonomy", "/api/autonomy?repo=octo/scratch"} {
				tt.switches.reads = 0
				var body struct {
					Projects json.RawMessage `json:"auto_merge_projects"`
				}
				rec := getAutonomyAt(t, &stubMeasured{}, tt.switches, target)
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if got := string(body.Projects); got != tt.want {
					t.Errorf("%s auto_merge_projects = %s, want %s", target, got, tt.want)
				}
				if tt.switches.reads != 1 {
					t.Errorf("%s read the settings %d times, want once", target, tt.switches.reads)
				}
			}
		})
	}
}

func autoMergeStateAt(t *testing.T, switches AutoMergeStore, s *stubProjects, getenv func(string) string) (autoMergeState, string) {
	t.Helper()
	var logs strings.Builder
	mux := newMux(Deps{
		SPA:       fstest.MapFS{},
		Logger:    slog.New(slog.NewTextHandler(&logs, nil)),
		Measured:  &stubMeasured{},
		AutoMerge: switches,
		Projects:  ProjectStores{Projects: s},
		Getenv:    getenv,
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/autonomy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var body struct {
		AutoMerge autoMergeState `json:"auto_merge"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	return body.AutoMerge, logs.String()
}

// TestAutonomyNamesAListedProjectWithNoSavedFrontEndChoice asserts a listed
// project the settings do not name yet waits once seeded, while an unseeded
// already-listed project starts on unless its repository is named in the paths.
func TestAutonomyNamesAListedProjectWithNoSavedFrontEndChoice(t *testing.T) {
	listed := []dispatcher.PhaseProject{{Repository: "Octo/Widget"}, {Repository: "octo/other"}}
	unseeded := &stubAutoMerge{enabled: true, repositories: map[string]bool{"octo/widget": true}}
	state, _ := autoMergeStateAt(t, unseeded, &stubProjects{listed: listed}, func(string) string { return "" })
	if len(state.FrontEndOff) != 0 {
		t.Fatalf("unseeded front_end_off = %v, want every existing listed project on", state.FrontEndOff)
	}
	state, _ = autoMergeStateAt(t, unseeded, &stubProjects{listed: listed}, func(key string) string {
		if key == "WINGMAN_FRONT_END_PATHS" {
			return `{"octo/other":["web/"]}`
		}
		return ""
	})
	if !reflect.DeepEqual(state.FrontEndOff, []string{"octo/other"}) {
		t.Fatalf("named front_end_off = %v, want only the named project", state.FrontEndOff)
	}
	seeded := &stubAutoMerge{enabled: true, repositories: map[string]bool{"octo/widget": true}, frontEndSeeded: true}
	state, _ = autoMergeStateAt(t, seeded, &stubProjects{listed: listed}, func(string) string { return "" })
	if !reflect.DeepEqual(state.FrontEndOff, []string{"octo/other", "octo/widget"}) {
		t.Fatalf("seeded front_end_off = %v, want unnamed projects off", state.FrontEndOff)
	}
	withoutEnv(t, "WINGMAN_FRONT_END_PATHS")
	state, _ = autoMergeStateAt(t, unseeded, &stubProjects{listed: listed}, nil)
	if !reflect.DeepEqual(state.FrontEndOff, []string{"octo/other", "octo/widget"}) {
		t.Fatalf("unreadable front_end_off = %v, want every unseeded project waiting", state.FrontEndOff)
	}
}

// TestAutonomyKeepsSavedFrontEndChoicesWhenTheProjectListCannotBeRead asserts
// the listed projects' omission is logged and the saved choices still name the
// projects known to wait.
func TestAutonomyKeepsSavedFrontEndChoicesWhenTheProjectListCannotBeRead(t *testing.T) {
	state, logs := autoMergeStateAt(t,
		&stubAutoMerge{enabled: true, repositories: map[string]bool{"octo/widget": true},
			frontEnd: map[string]bool{"octo/widget": false}},
		&stubProjects{listedErr: errors.New("firestore unreachable")}, nil)
	if !reflect.DeepEqual(state.FrontEndOff, []string{"octo/widget"}) {
		t.Fatalf("front_end_off = %v, want the saved off choice", state.FrontEndOff)
	}
	if !strings.Contains(logs, "msg=frontEndProjectsUnread") {
		t.Fatalf("log = %q, want the project list failure logged", logs)
	}
}

// TestRenderProjectAutoMergeReportsUnreadSettingsOff asserts a repository is off
// when the settings could not be read, even where the value they were read as is on.
func TestRenderProjectAutoMergeReportsUnreadSettingsOff(t *testing.T) {
	got := renderProjectAutoMerge(store.AutoMergeSetting{Enabled: true, Repositories: map[string]bool{"octo/scratch": true}}, errors.New("firestore unreachable"))
	want := []projectAutoMerge{{Repository: "octo/scratch", Reason: "switch-unread"}}
	if !slices.Equal(got, want) {
		t.Fatalf("auto_merge_projects = %+v, want %+v", got, want)
	}
}

// TestAutonomyNamesTheEscapedPR asserts the state names the PR whose escape
// holds auto-merge off (AC8).
func TestAutonomyNamesTheEscapedPR(t *testing.T) {
	escaped := &stubAutoMerge{enabled: true,
		escaped: dispatcher.MergeEscape{Repo: "octo/scratch", PR: 341, By: 350, Reason: dispatcher.EscapeFixed}}
	state := readAutoMerge(t, ratedMerges(measuredAt(), 0), escaped)
	if state["escaped_pr"] != 341.0 || state["escaped_repo"] != "octo/scratch" ||
		state["escaped_by"] != 350.0 || state["escaped_reason"] != "fixed" {
		t.Fatalf("auto_merge = %v, want the escaped PR and how it escaped", state)
	}
}

// TestAutonomyReportsAnOffSwitchBesideTheRate asserts the switch off is reported
// on its own, with the rate still read beside it (AC1).
func TestAutonomyReportsAnOffSwitchBesideTheRate(t *testing.T) {
	state := readAutoMerge(t, ratedMerges(measuredAt(), 0), &stubAutoMerge{})

	if state["switch_on"] != false || state["effective"] != false {
		t.Errorf("auto_merge = %v, want the switch off and no effect", state)
	}
	if state["reason"] != "switch-off" || state["rate_reason"] != "on" {
		t.Errorf("auto_merge = %v, want the rate still read and the switch named as the reason", state)
	}
}

// TestAutonomyReportsASwitchItCannotReadAsOff asserts a switch that cannot be
// read is reported off with the reason, never on (AC4).
func TestAutonomyReportsASwitchItCannotReadAsOff(t *testing.T) {
	var log strings.Builder
	mux := newMux(Deps{
		SPA:       fstest.MapFS{},
		Logger:    slog.New(slog.NewTextHandler(&log, nil)),
		Measured:  &stubMeasured{merges: ratedMerges(measuredAt(), 0)},
		AutoMerge: &stubAutoMerge{enabled: true, readErr: errors.New("firestore unreachable")},
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/autonomy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	state, ok := body["auto_merge"].(map[string]any)
	if !ok {
		t.Fatalf("auto_merge = %v, want the switch and the rate", body["auto_merge"])
	}
	if state["switch_on"] != false || state["effective"] != false || state["reason"] != "switch-unread" {
		t.Errorf("auto_merge = %v, want the unread switch reported off with the reason", state)
	}
	if !strings.Contains(log.String(), "autoMergeSettingsUnread") {
		t.Errorf("log = %q, want the unread settings reported", log.String())
	}
}

// TestRenderAutoMergeReportsUnreadSettingsOffWhateverTheyHold asserts settings
// that could not be read are off even where the value they were read as is on.
func TestRenderAutoMergeReportsUnreadSettingsOffWhateverTheyHold(t *testing.T) {
	got := renderAutoMerge(ratedMerges(measuredAt(), 0),
		store.AutoMergeSetting{Enabled: true, Repositories: map[string]bool{"octo/scratch": true},
			FrontEnd: map[string]bool{"octo/scratch": false}}, errors.New("firestore unreachable"))
	want := autoMergeState{FrontEndOff: []string{}, RateValue: "0.0%", Guideline: "20.0%", Window: 30, Reason: "switch-unread", RateReason: "on", EscapeDays: 7}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("auto_merge = %+v, want %+v", got, want)
	}
}

// TestRenderAutoMergeKeepsTheRatesOwnReasonWhileTheSwitchIsOff asserts the page can tell a
// switched-off auto-merge with a rate from one with none, since Reason names the switch.
func TestRenderAutoMergeKeepsTheRatesOwnReasonWhileTheSwitchIsOff(t *testing.T) {
	got := renderAutoMerge(nil, store.AutoMergeSetting{}, nil)
	if got.Reason != "switch-off" || got.RateReason != "too-few-measured" {
		t.Fatalf("reason = %q, rate reason = %q, want the switch named and the rate's own reason kept", got.Reason, got.RateReason)
	}
}

// postAutoMerge posts body to the auto-merge endpoint under contentType, empty
// for a request carrying no content type at all.
func postAutoMerge(t *testing.T, mux *http.ServeMux, contentType, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/auto-merge", strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// TestAutoMergeSetsTheSwitchItIsGiven asserts the endpoint sets the switch its
// store holds and answers the state it set (AC2).
func TestAutoMergeSetsTheSwitchItIsGiven(t *testing.T) {
	stored := autoMergeOn()
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), AutoMerge: stored})
	rec := postAutoMerge(t, mux, "application/json", `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if stored.enabled || stored.setAt.IsZero() {
		t.Fatalf("stored = %v at %v, want off recorded", stored.enabled, stored.setAt)
	}
	if got, want := rec.Body.String(), "{\"enabled\":false}\n"; got != want {
		t.Errorf("body = %q, want %q", got, want)
	}
}

// TestAutoMergeRefusesABodyNamingNoSetting asserts a request that does not say
// whether auto-merge is enabled is refused, so a body naming nothing never reads
// as off (AC3).
func TestAutoMergeRefusesABodyNamingNoSetting(t *testing.T) {
	stored := autoMergeOn()
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), AutoMerge: stored})
	for _, body := range []string{`{}`, `not json`, `{"autoMerge":false}`} {
		if rec := postAutoMerge(t, mux, "application/json", body); rec.Code != http.StatusBadRequest {
			t.Errorf("body %q = %d, want %d", body, rec.Code, http.StatusBadRequest)
		}
	}
	if !stored.enabled || !stored.setAt.IsZero() {
		t.Errorf("stored = %v at %v, want a refused body to write nothing", stored.enabled, stored.setAt)
	}
}

// TestAutoMergeRefusesANonJSONContentType asserts the write needs a JSON body,
// which a browser cannot send cross-origin without a preflight: a page that is
// not the surface cannot set the switch with the session IAP establishes (AC3).
func TestAutoMergeRefusesANonJSONContentType(t *testing.T) {
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), AutoMerge: &stubAutoMerge{}})
	for _, contentType := range []string{"", "text/plain", "application/x-www-form-urlencoded"} {
		if rec := postAutoMerge(t, mux, contentType, `{"enabled":false}`); rec.Code != http.StatusUnsupportedMediaType {
			t.Errorf("content type %q = %d, want %d", contentType, rec.Code, http.StatusUnsupportedMediaType)
		}
	}
}

// TestAutoMergeAnswersTheWriteAlone asserts the endpoint takes the write and
// nothing else: the state is read from the autonomy view, so a read of the
// switch's own path is no endpoint.
func TestAutoMergeAnswersTheWriteAlone(t *testing.T) {
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger(), AutoMerge: &stubAutoMerge{}})
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, "/api/auto-merge", strings.NewReader(`{"enabled":false}`)))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s = %d, want %d", method, rec.Code, http.StatusMethodNotAllowed)
		}
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auto-merge", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

// TestAutoMergeWithoutAStoreIsUnavailable asserts a local run with no store
// answers 503 rather than recording a switch nowhere.
func TestAutoMergeWithoutAStoreIsUnavailable(t *testing.T) {
	mux := newMux(Deps{SPA: fstest.MapFS{}, Logger: discardLogger()})
	if rec := postAutoMerge(t, mux, "application/json", `{"enabled":false}`); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
}

// TestAutoMergeReportsAStoreItCannotWrite asserts a failed write is a 500 with
// the failure reported, and answers no state the switch did not take.
func TestAutoMergeReportsAStoreItCannotWrite(t *testing.T) {
	var log strings.Builder
	mux := newMux(Deps{
		SPA:       fstest.MapFS{},
		Logger:    slog.New(slog.NewTextHandler(&log, nil)),
		AutoMerge: &stubAutoMerge{setErr: errors.New("firestore unreachable")},
	})
	if rec := postAutoMerge(t, mux, "application/json", `{"enabled":false}`); rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	if !strings.Contains(log.String(), "autoMergeSwitchNotSet") {
		t.Fatalf("log = %q, want the failed write reported", log.String())
	}
}

// openRowsOf is the open PR list an autonomy answer served.
func openRowsOf(t *testing.T, body string) []map[string]any {
	t.Helper()
	var blocks struct {
		Rewrite struct {
			Open []map[string]any `json:"open"`
		} `json:"rewrite"`
	}
	if err := json.Unmarshal([]byte(body), &blocks); err != nil {
		t.Fatal(err)
	}
	return blocks.Rewrite.Open
}

// rewriteWithoutOpen is an autonomy answer's rewrite block with its open list
// dropped, so a test can compare every other field.
func rewriteWithoutOpen(t *testing.T, body string) string {
	t.Helper()
	var whole map[string]any
	if err := json.Unmarshal([]byte(body), &whole); err != nil {
		t.Fatal(err)
	}
	rewrite, ok := whole["rewrite"].(map[string]any)
	if !ok {
		t.Fatalf("rewrite = %v, want the figures", whole["rewrite"])
	}
	delete(rewrite, "open")
	out, err := json.Marshal(rewrite)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// openPRsNumbers is the numbers of the open PRs an answer served, in its order.
func openPRsNumbers(t *testing.T, body string) []int {
	t.Helper()
	rows := openRowsOf(t, body)
	numbers := make([]int, 0, len(rows))
	for _, row := range rows {
		number, _ := row["pr"].(float64)
		numbers = append(numbers, int(number))
	}
	return numbers
}

// TestAutonomyServesTheOpenPRsOldestFirstWithTheirRates asserts the open list
// carries each open runner PR's repository, number, link, title, opened time and
// lines, with the rate the merged rows print and its number beside it, and no
// rate for a head with an unmeasured commit (AC1).
func TestAutonomyServesTheOpenPRsOldestFirstWithTheirRates(t *testing.T) {
	at := time.Date(2026, 10, 15, 9, 0, 0, 0, time.UTC)
	// The rows arrive out of order, so the test proves the response orders them
	// rather than trusting the reader.
	open := []dispatcher.OpenRewrite{
		{Repo: "octo/scratch", PR: 142, Title: "feat(runner): FRG-142 add the third widget",
			URL: "https://github.com/octo/scratch/pull/142", OpenedAt: at.Add(2 * time.Hour),
			AgentLines: 100, OwnerLines: 10, UnmeasuredCommits: 1},
		{Repo: "octo/scratch", PR: 140, Title: "feat(runner): FRG-140 add the first widget",
			URL: "https://github.com/octo/scratch/pull/140", OpenedAt: at,
			AgentLines: 100, OwnerLines: 50},
		{Repo: "octo/other", PR: 141, Title: "feat(runner): FRG-141 add the second widget",
			URL: "https://github.com/octo/other/pull/141", OpenedAt: at.Add(time.Hour)},
	}
	body := getAutonomyWithOpen(t, &stubMeasured{}, &stubOpenRewrites{prs: open}, "/api/autonomy").Body.String()

	rows := openRowsOf(t, body)
	if len(rows) != 3 {
		t.Fatalf("open = %v, want the three open PRs", rows)
	}
	if got, want := slices.Sorted(maps.Keys(rows[0])), []string{"agent_lines", "opened_at", "owner_lines", "pr", "rate", "rate_value", "repo", "title", "url"}; !slices.Equal(got, want) {
		t.Errorf("open row keys = %v, want %v", got, want)
	}
	if got, want := openPRsNumbers(t, body), []int{140, 141, 142}; !slices.Equal(got, want) {
		t.Errorf("open PRs = %v, want %v, oldest opened first", got, want)
	}
	first := rows[0]
	if first["repo"] != "octo/scratch" || first["pr"] != 140.0 ||
		first["url"] != "https://github.com/octo/scratch/pull/140" ||
		first["title"] != "feat(runner): FRG-140 add the first widget" ||
		first["opened_at"] != "2026-10-15T09:00:00Z" ||
		first["agent_lines"] != 100.0 || first["owner_lines"] != 50.0 ||
		first["rate"] != "50.0%" || first["rate_value"] != 0.5 {
		t.Errorf("first open PR = %v, want its repository, number, link, title, opened time and lines at 50.0%%", first)
	}
	if second := rows[1]; second["rate"] != "no agent lines" || second["rate_value"] != nil {
		t.Errorf("open PR with no agent lines = %v, want the words and no number", second)
	}
	if third := rows[2]; third["rate"] != "unmeasured commit" || third["rate_value"] != nil {
		t.Errorf("open PR with an unmeasured commit = %v, want the words and no number", third)
	}
}

// TestAutonomyOrdersOpenPRsATieByRepositoryThenNumber asserts PRs opened at the
// same moment are ordered by repository and then by number, not by the order the
// record's reader returned them: the tie-break is what makes the order total when
// two rows share an opened time.
func TestAutonomyOrdersOpenPRsATieByRepositoryThenNumber(t *testing.T) {
	at := measuredAt()
	open := []dispatcher.OpenRewrite{
		{Repo: "octo/scratch", PR: 205, OpenedAt: at},
		{Repo: "octo/other", PR: 300, OpenedAt: at},
		{Repo: "octo/scratch", PR: 201, OpenedAt: at},
	}
	body := getAutonomyWithOpen(t, &stubMeasured{}, &stubOpenRewrites{prs: open}, "/api/autonomy").Body.String()
	if got, want := openPRsNumbers(t, body), []int{300, 201, 205}; !slices.Equal(got, want) {
		t.Errorf("open = %v, want %v: octo/other before octo/scratch, then ascending numbers", got, want)
	}
}

// TestAutonomyServesNoOpenPRsAsAnEmptyList asserts the open list is [] rather
// than null when the record holds nothing or the surface holds no record (AC2).
func TestAutonomyServesNoOpenPRsAsAnEmptyList(t *testing.T) {
	for _, tc := range []struct {
		name string
		open OpenRewriteReader
	}{
		{"no record", nil},
		{"empty record", &stubOpenRewrites{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body struct {
				Rewrite struct {
					Open json.RawMessage `json:"open"`
				} `json:"rewrite"`
			}
			rec := getAutonomyWithOpen(t, &stubMeasured{}, tc.open, "/api/autonomy")
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if got := string(body.Rewrite.Open); got != "[]" {
				t.Errorf("open = %s, want []", got)
			}
		})
	}
}

// TestAutonomyScopedToARepositoryServesItsOwnOpenPRs asserts the repo parameter
// narrows the open list as it narrows the merged figures, and the unscoped answer
// keeps every repository's (AC3).
func TestAutonomyScopedToARepositoryServesItsOwnOpenPRs(t *testing.T) {
	at := measuredAt()
	// The repository names differ in case from the scoped parameter, so the
	// scoping proves it compares without regard to case.
	open := []dispatcher.OpenRewrite{
		{Repo: "Octo/Scratch", PR: 220, OpenedAt: at},
		{Repo: "octo/other", PR: 221, OpenedAt: at.Add(time.Hour)},
		{Repo: "OCTO/scratch", PR: 222, OpenedAt: at.Add(2 * time.Hour)},
	}
	reader := &stubMeasured{merges: twoRepositories()}
	record := &stubOpenRewrites{prs: open}

	whole := getAutonomyWithOpen(t, reader, record, "/api/autonomy").Body.String()
	if got, want := openPRsNumbers(t, whole), []int{220, 221, 222}; !slices.Equal(got, want) {
		t.Errorf("unscoped open = %v, want %v", got, want)
	}
	scoped := getAutonomyWithOpen(t, reader, record, "/api/autonomy?repo=octo/scratch").Body.String()
	if got, want := openPRsNumbers(t, scoped), []int{220, 222}; !slices.Equal(got, want) {
		t.Errorf("octo/scratch open = %v, want %v", got, want)
	}
}

// TestAutonomyOpenPRsAreInNoMergedFigure asserts an open PR reaches the open
// list alone: every other rewrite field is the one the same merges serve with no
// open PR (AC4).
func TestAutonomyOpenPRsAreInNoMergedFigure(t *testing.T) {
	merges := twoRepositories()
	without := getAutonomyWithOpen(t, &stubMeasured{merges: merges}, &stubOpenRewrites{}, "/api/autonomy").Body.String()
	with := getAutonomyWithOpen(t, &stubMeasured{merges: merges}, &stubOpenRewrites{prs: []dispatcher.OpenRewrite{
		{Repo: "octo/scratch", PR: 500, Title: "still open", OpenedAt: measuredAt(), AgentLines: 100, OwnerLines: 5},
	}}, "/api/autonomy").Body.String()

	if got, want := rewriteWithoutOpen(t, with), rewriteWithoutOpen(t, without); got != want {
		t.Errorf("figures with an open PR = %s, want the same figures %s", got, want)
	}
	if got := openPRsNumbers(t, with); !slices.Equal(got, []int{500}) {
		t.Errorf("open = %v, want the one open PR", got)
	}
}

// TestAutonomyServesAPRInBothRecordsAsMergedOnly asserts a PR that merged after
// the record was written is served as merged and dropped from the open list,
// whatever the case of its repository (AC4).
func TestAutonomyServesAPRInBothRecordsAsMergedOnly(t *testing.T) {
	at := measuredAt()
	// Each merged PR names its repository in a case the open record does not, one
	// way round each, so the match is proven to ignore case on both sides.
	merges := []dispatcher.Sample{{
		Run: "run-1", Repo: "Octo/Scratch", PR: 143, MergedAt: at,
		Rewrite: dispatcher.Rewrite{AgentLines: 100, OwnerLines: 50},
	}, {
		Run: "run-2", Repo: "octo/scratch", PR: 145, MergedAt: at,
		Rewrite: dispatcher.Rewrite{AgentLines: 100, OwnerLines: 50},
	}}
	open := []dispatcher.OpenRewrite{
		{Repo: "octo/scratch", PR: 143, Title: "merged since the record", OpenedAt: at.Add(-time.Hour)},
		{Repo: "Octo/Scratch", PR: 145, Title: "merged since the record", OpenedAt: at.Add(-time.Hour)},
		{Repo: "octo/scratch", PR: 144, Title: "still open", OpenedAt: at},
	}
	rec := getAutonomyWithOpen(t, &stubMeasured{merges: merges}, &stubOpenRewrites{prs: open}, "/api/autonomy")

	if got, want := openPRsNumbers(t, rec.Body.String()), []int{144}; !slices.Equal(got, want) {
		t.Errorf("open = %v, want %v: a merged PR is served as merged alone", got, want)
	}
	var body struct {
		Rewrite struct {
			PRs []struct {
				PR int `json:"pr"`
			} `json:"prs"`
		} `json:"rewrite"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Rewrite.PRs) != 2 {
		t.Errorf("prs = %v, want the merged PRs 143 and 145", body.Rewrite.PRs)
	}
}

// TestAutonomyServesAMergedPRWithNoRunRowAsOpen asserts a PR still in the record
// after it merged is served as open while no measured run row names it, because
// only a measured merge drops it: the poll that records the merge replaces the
// field, and the next response serves it as merged.
func TestAutonomyServesAMergedPRWithNoRunRowAsOpen(t *testing.T) {
	at := measuredAt()
	open := []dispatcher.OpenRewrite{
		{Repo: "octo/scratch", PR: 150, Title: "merged but not yet measured", OpenedAt: at,
			AgentLines: 100, OwnerLines: 50},
	}
	rec := getAutonomyWithOpen(t, &stubMeasured{}, &stubOpenRewrites{prs: open}, "/api/autonomy")

	if got, want := openPRsNumbers(t, rec.Body.String()), []int{150}; !slices.Equal(got, want) {
		t.Errorf("open = %v, want %v: a merged PR with no measured row stays open", got, want)
	}
	var body struct {
		Rewrite struct {
			PRs []struct {
				PR int `json:"pr"`
			} `json:"prs"`
		} `json:"rewrite"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Rewrite.PRs) != 0 {
		t.Errorf("prs = %v, want no measured merge", body.Rewrite.PRs)
	}
}

// TestAutonomyServesTheMergedFiguresWhenTheOpenRecordCannotBeRead asserts a
// record that cannot be read leaves the merged figures as they are, serves an
// empty open list, reports the failure once and still answers 200 (AC5).
func TestAutonomyServesTheMergedFiguresWhenTheOpenRecordCannotBeRead(t *testing.T) {
	logger, logs := captureLogger()
	merges := twoRepositories()
	mux := newMux(Deps{
		SPA: fstest.MapFS{}, Logger: logger,
		Measured:     &stubMeasured{merges: merges},
		OpenRewrites: &stubOpenRewrites{err: errors.New("firestore unreachable")},
	})
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/autonomy", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if got := openPRsNumbers(t, rec.Body.String()); len(got) != 0 {
		t.Errorf("open = %v, want none", got)
	}
	without := getAutonomyWithOpen(t, &stubMeasured{merges: merges}, nil, "/api/autonomy").Body.String()
	if got, want := rewriteWithoutOpen(t, rec.Body.String()), rewriteWithoutOpen(t, without); got != want {
		t.Errorf("figures = %s, want the merged figures %s", got, want)
	}
	if got := strings.Count(logs.String(), "openRewritesUnread"); got != 1 {
		t.Errorf("openRewritesUnread logged %d times, want once: %s", got, logs.String())
	}
}
