package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

const testSHA = "ee66687aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

type fakeObjects map[string][]byte

func (f fakeObjects) ReadObject(_ context.Context, name string) ([]byte, error) {
	b, ok := f[name]
	if !ok {
		return nil, ErrObjectNotFound
	}
	return b, nil
}

func (f fakeObjects) CreateObject(_ context.Context, name string, r io.Reader) error {
	if _, ok := f[name]; ok {
		return fmt.Errorf("%s exists", name)
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	f[name] = b
	return nil
}

type fakeRecords map[string]Record

func (f fakeRecords) GetRecord(_ context.Context, id string) (Record, error) {
	r, ok := f[id]
	if !ok {
		return Record{}, ErrRecordNotFound
	}
	return r, nil
}

func (f fakeRecords) PutRecord(_ context.Context, id string, r Record) error {
	f[id] = r
	return nil
}

var testTicket = Ticket{ID: "ABC-12", Title: "feat(x): add a file", Size: "S", SizedBy: "test", Body: "Add a file."}

var testIdentity = Identity{Account: "octo", Owner: "octo"}

type fakeAgent struct {
	calls   int
	prompt  string
	prompts []string
	// rules records the rules head every call received, in order — the build's
	// rounds and the review pass all carry the projection's rules, since a
	// review checks the diff against the conventions the build was given.
	rules []string
	// dirs records the directory every call ran in, in order.
	dirs []string
	// sessions records the session id every call received, in order — the
	// pre-PR loop's check-rebuild and fix rounds must continue the same one.
	sessions []string
	// deadlines records the deadline of the context every call received, in
	// order — empty (the zero Time) for a call with no deadline.
	deadlines []time.Time
	edit      func(dir string) error
	events    string
	// eventsFn, when set, overrides events per call (its 1-based call number).
	eventsFn func(call int) string
	stderr   string
	// stderrFn, when set, overrides stderr per call (its 1-based call number).
	stderrFn func(call int) string
	err      error
	// errFn, when set, overrides err per call (its 1-based call number).
	errFn func(call int) error
}

func (a *fakeAgent) Run(ctx context.Context, dir, session, prompt, rules string, stdout, stderr io.Writer) error {
	a.calls++
	a.prompt = prompt
	a.prompts = append(a.prompts, prompt)
	a.rules = append(a.rules, rules)
	a.dirs = append(a.dirs, dir)
	a.sessions = append(a.sessions, session)
	deadline, _ := ctx.Deadline()
	a.deadlines = append(a.deadlines, deadline)
	if a.edit != nil {
		if err := a.edit(dir); err != nil {
			return err
		}
	}
	events := a.events
	if a.eventsFn != nil {
		events = a.eventsFn(a.calls)
	}
	if _, err := io.WriteString(stdout, events); err != nil {
		return err
	}
	stderrText := a.stderr
	if a.stderrFn != nil {
		stderrText = a.stderrFn(a.calls)
	}
	if stderrText != "" {
		if _, err := io.WriteString(stderr, stderrText); err != nil {
			return err
		}
	}
	if a.errFn != nil {
		return a.errFn(a.calls)
	}
	return a.err
}

// reviewEvent is one text event carrying the review agent's final
// message: a review-findings block naming findings, empty for a clean review.
func reviewEvent(findings string) string {
	return `{"type":"text","part":{"type":"text","text":` + strconv.Quote("```review-findings\n"+findings+"\n```") + `}}` + "\n"
}

// reports holds every summary a build reported; a build must report exactly one.
type reports []Summary

func (r *reports) last(t *testing.T) Summary {
	t.Helper()
	if len(*r) != 1 {
		t.Fatalf("%d summaries reported, want 1", len(*r))
	}
	s := (*r)[0]
	if !buildEndings[ending{s.Outcome, s.StopReason, s.Phase}] {
		t.Fatalf("reported %s/%s at %q, which the record job rejects", s.Outcome, s.StopReason, s.Phase)
	}
	return s
}

// alwaysPassChecks is the Checks fake most tests use: RunChecks's own
// behavior is checks_test.go's concern, not this file's.
func alwaysPassChecks(context.Context, string, []string) (string, string, error) { return "", "", nil }

// assertRecordable reports sum as one the record job can read: the build and the
// job that reads its summary apply the same validation, so a field the build sets
// outside it loses the whole summary, findings and all.
func assertRecordable(t *testing.T, c BuildConfig, sum Summary) {
	t.Helper()
	raw, err := sum.Encode()
	if err != nil {
		t.Fatalf("encoding the summary: %v", err)
	}
	if _, err := ParseSummary(raw, c.AttemptID, c.Ticket, sum.StartedAt.Add(time.Hour)); err != nil {
		t.Fatalf("the record job rejects the summary: %v (findings only = %v, open = %d)",
			err, sum.FindingsOnly, sum.ReviewFindingsOpen)
	}
}

// alwaysCoversGuards is the PackageTests fake most tests use: breaking any
// guard fails a test in its package, so the guard scan reports nothing and a
// test that wants a finding scripts its own runner. The scan's own behaviour is
// guards_test.go's concern, not this file's.
func alwaysCoversGuards(context.Context, string, string) (bool, string, error) { return true, "", nil }

func testDeps(projections fakeObjects, agent *fakeAgent) (BuildDeps, fakeObjects, *reports) {
	completions, reported := fakeObjects{}, &reports{}
	return BuildDeps{
		Projections:  projections,
		Completions:  completions,
		Agent:        agent,
		ReviewAgent:  &fakeAgent{events: reviewEvent("")},
		Checks:       alwaysPassChecks,
		PackageTests: alwaysCoversGuards,
		Report: func(s Summary) error {
			*reported = append(*reported, s)
			return nil
		},
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now:    time.Now,
	}, completions, reported
}

func testConfig(t *testing.T, repo string) BuildConfig {
	return BuildConfig{
		AttemptID:    "42-1",
		Repo:         repo,
		TempDir:      t.TempDir(),
		Pointer:      DefaultPointer,
		Model:        "p/m",
		PlanModels:   []string{"p/m"},
		ReviewModels: []string{"p/r"},
		Identity:     testIdentity,
		Ticket:       testTicket,
	}
}

// stepModels are sum's steps of phase p, in the order they ran.
func stepModels(sum Summary, p Phase) []string {
	var models []string
	for _, st := range sum.Steps {
		if st.Phase == p {
			models = append(models, st.Model)
		}
	}
	return models
}

func TestBuildFailsClosedWithoutAProjection(t *testing.T) {
	projectionPath := "projections/" + testSHA + "/" + buildProjectionFile
	tests := []struct {
		name       string
		objects    fakeObjects
		wantReason StopReason
	}{
		{"missing pointer", fakeObjects{projectionPath: []byte("rules " + ticketSentinel)}, StopProjectionMissing},
		{"missing projection", fakeObjects{DefaultPointer: []byte(testSHA + "\n")}, StopProjectionMissing},
		{"pointer is not a sha", fakeObjects{DefaultPointer: []byte("main")}, StopProjectionInvalid},
		{"projection without a sentinel", fakeObjects{DefaultPointer: []byte(testSHA), projectionPath: []byte("rules")},
			StopProjectionInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := &fakeAgent{}
			deps, completions, reported := testDeps(tt.objects, agent)
			c := testConfig(t, initRepo(t))

			_, err := Build(context.Background(), deps, c)
			if err == nil {
				t.Fatal("Build succeeded without a projection")
			}
			if agent.calls != 0 {
				t.Fatalf("agent ran %d times, want 0", agent.calls)
			}
			if len(completions) != 0 {
				t.Fatalf("completions uploaded: %v", completions)
			}
			sum := reported.last(t)
			if sum.Outcome != OutcomeStopped || sum.StopReason != tt.wantReason || sum.Phase != PhaseProjection {
				t.Fatalf("summary = %s/%s at %s, want stopped/%s at projection",
					sum.Outcome, sum.StopReason, sum.Phase, tt.wantReason)
			}
		})
	}
}

func TestBuildCommitsAndBundlesTheAgentsEdits(t *testing.T) {
	repo := initRepo(t)
	objects := fakeObjects{
		DefaultPointer: []byte(testSHA + "\n"),
		"projections/" + testSHA + "/" + buildProjectionFile: []byte("# Rules\n\n# The ticket\n\n" + ticketSentinel + "\n"),
	}
	agent := &fakeAgent{
		edit: func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "version.go"), []byte("package x\n"), 0o600)
		},
		events: `{"type":"step_finish","part":{"tokens":{"input":10,"output":2,"cache":{"read":90}},"cost":0.5}}` + "\n",
	}
	deps, completions, reported := testDeps(objects, agent)
	c := testConfig(t, repo)

	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed || res.Branch != "wingman/abc-12-42-1" {
		t.Fatalf("result = %+v", res)
	}
	if !strings.HasPrefix(agent.rules[0], "# Rules") {
		t.Fatalf("build round's rules = %q, want the projection's rules head", agent.rules[0])
	}
	if !strings.HasPrefix(agent.prompt, testTicket.Text()) ||
		!strings.HasSuffix(agent.prompt, testTicket.Text()+"\n\n\n"+commitMessageInstruction) {
		t.Fatalf("prompt does not carry the ticket then the commit-message instruction: %q", agent.prompt)
	}

	rec := reported.last(t)
	if rec.Outcome != OutcomeBuilt || rec.RuleStackSHA != testSHA || rec.Branch != res.Branch {
		t.Fatalf("summary = %+v", rec)
	}
	if !slices.Equal(rec.EditedFiles, []string{"version.go"}) {
		t.Fatalf("edited files = %q", rec.EditedFiles)
	}
	if rec.DiffLines.Added == 0 {
		t.Fatalf("diff lines = %+v, want the added file counted", rec.DiffLines)
	}
	if len(rec.Steps) != 2 {
		t.Fatalf("steps = %+v, want the build round then the review pass", rec.Steps)
	}
	if !rec.Ready {
		t.Fatalf("ready = %v, want true: checks passed and the review found nothing", rec.Ready)
	}
	step := rec.Steps[0]
	if step.Tokens.Input != 10 || step.Tokens.CacheRead != 90 || step.Model != "p/m" || step.Phase != PhaseBuild || step.Round != 1 {
		t.Fatalf("step = %+v", step)
	}
	if got := completions[step.CompletionsObject]; !bytes.Equal(got, []byte(agent.events)) {
		t.Fatalf("completions object %q = %q", step.CompletionsObject, got)
	}
	if got := rec.Cache[string(PhaseBuild)]; got != (PhaseCache{FirstFresh: 10, FirstCached: 90, CachedShare: 0.9}) {
		t.Fatalf("cache = %+v, want the build round's own first request and the phase's share", rec.Cache)
	}
	if _, ok := rec.Cache[string(PhaseReview)]; ok {
		t.Fatalf("cache = %+v, want no entry for the review pass, which reported no model request", rec.Cache)
	}

	clone := t.TempDir()
	mustGit(t, clone, "clone", "-q", repo, ".")
	mustGit(t, clone, "fetch", "-q", res.BundlePath, res.Branch+":"+res.Branch)
	if files := mustGit(t, clone, "diff", "--name-only", "HEAD", res.Branch); files != "version.go\n" {
		t.Fatalf("bundle carries %q", files)
	}
}

// TestRecordPhaseCachePinsTheFirstRequestAndMovesTheShare asserts a phase's
// first-request figures come from the first round that reported a request, while
// its share covers every request the phase made — a later round moves the share
// and leaves the first-request figures where they were (AC1). A phase that
// reported no model request at all records nothing.
func TestRecordPhaseCachePinsTheFirstRequestAndMovesTheShare(t *testing.T) {
	sum := Summary{}
	sum.Steps = append(sum.Steps, Step{Phase: PhaseBuild, Round: 1, Tokens: Usage{Input: 10, CacheRead: 90}})
	recordPhaseCache(&sum, PhaseBuild, []Usage{{Input: 10, CacheRead: 90}})
	if want := (PhaseCache{FirstFresh: 10, FirstCached: 90, CachedShare: 0.9}); sum.Cache[string(PhaseBuild)] != want {
		t.Fatalf("cache = %+v, want the first round's own request and its share", sum.Cache)
	}

	sum.Steps = append(sum.Steps, Step{Phase: PhaseBuild, Round: 2, Tokens: Usage{Input: 90, CacheRead: 10}})
	recordPhaseCache(&sum, PhaseBuild, []Usage{{Input: 90, CacheRead: 10}})
	if want := (PhaseCache{FirstFresh: 10, FirstCached: 90, CachedShare: 0.5}); sum.Cache[string(PhaseBuild)] != want {
		t.Fatalf("cache = %+v, want the two rounds' 200 input tokens half cached", sum.Cache)
	}

	recordPhaseCache(&sum, PhaseReview, nil)
	if _, ok := sum.Cache[string(PhaseReview)]; ok {
		t.Fatalf("cache = %+v, want no entry for a phase that made no request", sum.Cache)
	}
}

// TestCachedShareIsZeroWithoutInput asserts a run that read no input reports no
// cached share rather than dividing by zero.
func TestCachedShareIsZeroWithoutInput(t *testing.T) {
	if got := CachedShare(0, 0); got != 0 {
		t.Fatalf("share = %v, want 0 for a run that read no input", got)
	}
}

// TestCachedShareCountsANegativeTokenCountAsZero asserts a negative count reads
// as no tokens rather than shrinking the denominator or the numerator.
func TestCachedShareCountsANegativeTokenCountAsZero(t *testing.T) {
	if got := CachedShare(-5, 10); got != 1 {
		t.Fatalf("share = %v, want 1: a negative fresh count reads as zero", got)
	}
	if got := CachedShare(10, -5); got != 0 {
		t.Fatalf("share = %v, want 0: a negative cached count reads as zero", got)
	}
	// Holds with or without the clamp, since a negative total is no share too;
	// it records the both-below-zero case.
	if got := CachedShare(-5, -5); got != 0 {
		t.Fatalf("share = %v, want 0: two counts below zero read as zero", got)
	}
}

// TestCachedShareStaysWithinOneWhenTheCountsOverflow asserts the share comes
// from the counts widened to float64, not from their int64 sum, which overflows
// for two counts near the maximum.
func TestCachedShareStaysWithinOneWhenTheCountsOverflow(t *testing.T) {
	const nearMax = math.MaxInt64 - 1
	if got := CachedShare(nearMax, math.MaxInt64); got < 0 || got > 1 || math.Abs(got-0.5) > 1e-9 {
		t.Fatalf("share = %v, want 0.5 from two counts near the maximum", got)
	}
}

// TestAddTokensReadsANegativeCountAsZero asserts a negative total or count adds
// nothing, a zero count adds nothing, and a positive count adds what it holds.
func TestAddTokensReadsANegativeCountAsZero(t *testing.T) {
	if got := AddTokens(10, -5); got != 10 {
		t.Fatalf("total = %v, want 10: the -5 token count reads as zero", got)
	}
	if got := AddTokens(-5, 10); got != 10 {
		t.Fatalf("total = %v, want 10: the -5 total reads as zero", got)
	}
	if got := AddTokens(10, 0); got != 10 {
		t.Fatalf("total = %v, want 10: a zero count adds nothing", got)
	}
	if got := AddTokens(0, 5); got != 5 {
		t.Fatalf("total = %v, want 5 from a total of zero", got)
	}
	if got := AddTokens(10, 5); got != 15 {
		t.Fatalf("total = %v, want 15", got)
	}
}

// TestAddTokensStopsAtTheInt64Maximum asserts a total near the maximum cannot
// wrap negative.
func TestAddTokensStopsAtTheInt64Maximum(t *testing.T) {
	if got := AddTokens(math.MaxInt64-1, 5); got != math.MaxInt64 {
		t.Fatalf("total = %v, want the int64 maximum", got)
	}
}

func TestBuildRecordsTheHarnessThatRanEachStep(t *testing.T) {
	for name, tt := range map[string]struct {
		defaultReady error
		want         string
	}{
		"the plan's default": {nil, "default"},
		"the plan's fallback when the default is not ready": {errors.New("the default has no key"), "fallback"},
	} {
		t.Run(name, func(t *testing.T) {
			order := planOrders(map[string][]string{"p": {"default", "fallback"}})
			harnesses := func(agent Agent) []Harness {
				return []Harness{fakeHarness{name: "default", ready: tt.defaultReady, agent: agent},
					fakeHarness{name: "fallback", agent: agent}}
			}
			buildAgent := &fakeAgent{edit: edit("version.go", "package x\n")}
			reviewAgent := &fakeAgent{events: reviewEvent("")}
			deps, _, reported := testDeps(validObjects(), buildAgent)
			deps.Agent = newRouter(order, ProfileBuild, harnesses(buildAgent)...)
			deps.ReviewAgent = newRouter(order, ProfileReview, harnesses(reviewAgent)...)
			c := testConfig(t, initRepo(t))

			if _, err := Build(context.Background(), deps, c); err != nil {
				t.Fatal(err)
			}
			steps := reported.last(t).Steps
			if len(steps) != 2 {
				t.Fatalf("steps = %+v, want the build round then the review pass", steps)
			}
			for _, st := range steps {
				if st.Harness != tt.want {
					t.Errorf("step %s/%d harness = %q, want %q", st.Phase, st.Round, st.Harness, tt.want)
				}
			}
		})
	}
}

// TestBuildLogsTheHarnessAndModelWhenAPhaseStarts asserts an agent phase logs
// exactly one start line naming the harness and model it begins with (AC3).
func TestBuildLogsTheHarnessAndModelWhenAPhaseStarts(t *testing.T) {
	buildAgent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, _ := testDeps(validObjects(), buildAgent)
	deps.Agent = testRouter(ProfileBuild, fakeHarness{name: "p", agent: buildAgent})
	deps.ReviewAgent = testRouter(ProfileReview, fakeHarness{name: "p", agent: &fakeAgent{events: reviewEvent("")}})
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	line := phaseStartLine(t, logs.String(), PhaseBuild)
	if !strings.Contains(line, "harness=p") || !strings.Contains(line, "model=p/m") {
		t.Fatalf("build phase start = %q, want it to name the harness and model", line)
	}
}

// phaseStartLine returns a phase's one phaseStarted log line, failing when the
// build logged more or fewer for it.
func phaseStartLine(t *testing.T, logs string, phase Phase) string {
	t.Helper()
	var lines []string
	for _, line := range strings.Split(logs, "\n") {
		if strings.Contains(line, "msg=phaseStarted") && strings.Contains(line, "phase="+string(phase)) {
			lines = append(lines, line)
		}
	}
	if len(lines) != 1 {
		t.Fatalf("%d phaseStarted lines for %s, want 1: %q", len(lines), phase, lines)
	}
	return lines[0]
}

func TestBuildReportsAFailedAgent(t *testing.T) {
	objects := fakeObjects{
		DefaultPointer: []byte(testSHA),
		"projections/" + testSHA + "/" + buildProjectionFile: []byte("# Rules\n" + ticketSentinel),
	}
	agent := &fakeAgent{events: "{}\n", err: errors.New("exit status 1")}
	deps, completions, reported := testDeps(objects, agent)
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded with a failed agent")
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeAgentFailed || rec.StopReason != StopAgentExit {
		t.Fatalf("record = %s/%s", rec.Outcome, rec.StopReason)
	}
	if len(rec.Steps) != 1 {
		t.Fatalf("steps = %+v, want exactly one", rec.Steps)
	}
	if _, ok := completions[rec.Steps[0].CompletionsObject]; !ok {
		t.Fatal("completions of a failed agent were not uploaded")
	}
}

func TestBuildClassifiesAProviderAllowanceExhaustionAsABudgetStopNotAgentFailed(t *testing.T) {
	agent := &fakeAgent{events: "{}\n", stderr: "Error: allowance exhausted for this billing period",
		err: errors.New("exit status 1")}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded with a failed agent")
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeBudgetStop || rec.StopReason != StopAllowanceExhausted {
		t.Fatalf("record = %s/%s, want a budget stop never escalated by FR-13", rec.Outcome, rec.StopReason)
	}
}

func TestBuildClassifiesAnOrdinaryAgentFailureUnchanged(t *testing.T) {
	agent := &fakeAgent{events: "{}\n", stderr: "Error: the model returned malformed output",
		err: errors.New("exit status 1")}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded with a failed agent")
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeAgentFailed || rec.StopReason != StopAgentExit {
		t.Fatalf("record = %s/%s, want the ordinary agent-failure classification", rec.Outcome, rec.StopReason)
	}
}

func TestBuildSubstitutesTheNextModelOnAnAvailabilityFailureAndRecordsBothAttempts(t *testing.T) {
	withFallbacks(t, testFallbackModel)
	agent := &fakeAgent{
		edit: edit("version.go", "package x\n"),
		errFn: func(call int) error {
			if call == 1 {
				return errors.New("exit status 1")
			}
			return nil
		},
		stderrFn: func(call int) string {
			if call == 1 {
				return "Error: no endpoints found for this model"
			}
			return ""
		},
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{"input":1}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	c.Model = DefaultModel()

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 {
		t.Fatalf("build agent ran %d times, want 2 (the unavailable attempt plus the substituted one)", agent.calls)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeBuilt {
		t.Fatalf("outcome = %s, want the substituted model's build to succeed", rec.Outcome)
	}
	want := fallbackModels(c.Model)[0]
	if rec.Steps[0].Model != c.Model || rec.Steps[0].Round != 1 || rec.Steps[1].Model != want || rec.Steps[1].Round != 2 {
		t.Fatalf("steps = %+v, want the original model recorded then the substitution (AC1)", rec.Steps)
	}
}

func TestBuildStopsWithModelUnavailableOnceTheAvailabilityOrderIsExhausted(t *testing.T) {
	withFallbacks(t, testFallbackModel)
	agent := &fakeAgent{stderr: "Error: no endpoints found for this model", err: errors.New("exit status 1")}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	c.Model = DefaultModel()

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded with every model in the order unavailable")
	}
	wantAttempts := 1 + len(fallbackModels(c.Model))
	if agent.calls != wantAttempts {
		t.Fatalf("build agent ran %d times, want %d (every model in the order tried once)", agent.calls, wantAttempts)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeInfraFailure || rec.StopReason != StopModelUnavailable {
		t.Fatalf("record = %s/%s, want an infra failure once the order is exhausted (AC3)", rec.Outcome, rec.StopReason)
	}
	if len(rec.Steps) != wantAttempts {
		t.Fatalf("steps = %d, want every attempt recorded (AC1)", len(rec.Steps))
	}
}

func TestBuildNeverSubstitutesOnAnOrdinaryAgentFailureEvenWithFallbacksConfigured(t *testing.T) {
	withFallbacks(t, testFallbackModel)
	agent := &fakeAgent{stderr: "Error: the model returned malformed output", err: errors.New("exit status 1")}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	c.Model = DefaultModel()

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded with a failed agent")
	}
	if agent.calls != 1 {
		t.Fatalf("build agent ran %d times, want 1: a content/quality failure must never trigger the fallback (AC2)",
			agent.calls)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeAgentFailed || rec.StopReason != StopAgentExit {
		t.Fatalf("record = %s/%s, want the ordinary agent-failure classification", rec.Outcome, rec.StopReason)
	}
}

// goConfig is testConfig running every phase on the Go plan, whose refusal
// phrases name its settings.
func goConfig(t *testing.T) BuildConfig {
	t.Helper()
	c := testConfig(t, initRepo(t))
	c.Model, c.PlanModels = "opencode-go/deepseek-v4.1-flash", []string{"opencode-go/deepseek-v4.1-flash"}
	c.ReviewModels = []string{"opencode-go/muse-ember-1.1"}
	return c
}

// TestBuildStopsOnAProviderSettingRefusalNamingTheSetting asserts a provider
// refusing the model over a plan setting stops the run with that setting in its
// detail.
func TestBuildStopsOnAProviderSettingRefusalNamingTheSetting(t *testing.T) {
	agent := &fakeAgent{stderr: `Error: 400 {"error":"This Go model trains on request data"}`, err: errors.New("exit status 1")}
	deps, _, reported := testDeps(validObjects(), agent)
	c := goConfig(t)

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded with a refused model")
	}
	if agent.calls != 1 {
		t.Fatalf("build agent ran %d times, want 1", agent.calls)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeStopped || rec.StopReason != StopProviderSetting ||
		!strings.Contains(rec.StopDetail, `"Privacy > Allow paid endpoints that train on request data"`) {
		t.Fatalf("record = %s/%s %q, want a provider-setting stop naming the setting", rec.Outcome, rec.StopReason, rec.StopDetail)
	}
}

func TestBuildStopsAPlanRefusedOverAProviderSetting(t *testing.T) {
	planAgent := &fakeAgent{stderr: "400 This Go model is hosted outside Europe and the United States", err: errors.New("exit status 1")}
	objects := validObjects()
	objects["projections/"+testSHA+"/"+planProjectionFile] = []byte("# Plan rules\n\n" + ticketSentinel)
	deps, _, reported := testDeps(objects, &fakeAgent{})
	deps.PlanAgent = planAgent
	c := goConfig(t)
	c.Ticket.Size = "M"

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded with a refused plan model")
	}
	rec := reported.last(t)
	if rec.Phase != PhasePlan || rec.Outcome != OutcomeStopped || rec.StopReason != StopProviderSetting ||
		!strings.Contains(rec.StopDetail, `"Privacy > Regions: Global"`) {
		t.Fatalf("record = %s %s/%s %q, want the plan stopped naming the setting", rec.Phase, rec.Outcome, rec.StopReason, rec.StopDetail)
	}
}

// planEvent is one text event carrying the plan agent's final message.
func planEvent(text string) string {
	return `{"type":"text","part":{"type":"text","text":` + strconv.Quote(text) + `}}` + "\n"
}

func TestBuildSkipsThePlanPhaseForAnSTicket(t *testing.T) {
	buildAgent := &fakeAgent{edit: func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "version.go"), []byte("package x\n"), 0o600)
	}}
	planAgent := &fakeAgent{}
	deps, _, reported := testDeps(validObjects(), buildAgent)
	deps.PlanAgent = planAgent
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if planAgent.calls != 0 {
		t.Fatalf("plan agent ran %d times for an S ticket, want 0", planAgent.calls)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeBuilt {
		t.Fatalf("outcome = %s/%s", rec.Outcome, rec.StopReason)
	}
	if _, ok := rec.DurationsMS[string(PhasePlan)]; ok {
		t.Fatal("an S ticket recorded a plan phase duration")
	}
}

func TestBuildRunsThePlanPhaseForAnMOrLTicket(t *testing.T) {
	planAgent := &fakeAgent{events: planEvent("plan\n\n```plan-files\nversion.go\n```")}
	buildAgent := &fakeAgent{edit: func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "version.go"), []byte("package x\n"), 0o600)
	}}
	objects := validObjects()
	objects["projections/"+testSHA+"/"+planProjectionFile] = []byte("# Plan rules\n\n" + ticketSentinel)
	deps, _, reported := testDeps(objects, buildAgent)
	deps.PlanAgent = planAgent
	c := testConfig(t, initRepo(t))
	c.Ticket.Size = "M"

	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed {
		t.Fatal("build did not change anything")
	}
	if planAgent.calls != 1 || !strings.HasPrefix(planAgent.rules[0], "# Plan rules") ||
		!strings.Contains(planAgent.prompt, "plan-files") {
		t.Fatalf("plan agent calls %d, rules %q, prompt %q", planAgent.calls, planAgent.rules, planAgent.prompt)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeBuilt {
		t.Fatalf("outcome = %s/%s", rec.Outcome, rec.StopReason)
	}
	if !rec.Ready {
		t.Fatal("ready = false, want ready for a build inside its plan")
	}
	var phases []Phase
	for _, st := range rec.Steps {
		phases = append(phases, st.Phase)
	}
	if !slices.Equal(phases, []Phase{PhasePlan, PhaseBuild, PhaseReview}) {
		t.Fatalf("steps = %v, want the plan phase, the build phase, then the review pass", phases)
	}
}

// TestBuildSkipsThePlanPhaseWhenTheTicketCarriesThePlanFiles covers the
// two-stage hand-off: a build the plan stage already fronted is handed its plan
// through the ticket and must not call the plan agent again.
func TestBuildSkipsThePlanPhaseWhenTheTicketCarriesThePlanFiles(t *testing.T) {
	buildAgent := &fakeAgent{edit: func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "version.go"), []byte("package x\n"), 0o600)
	}}
	planAgent := &fakeAgent{}
	deps, _, reported := testDeps(validObjects(), buildAgent)
	deps.PlanAgent = planAgent
	c := testConfig(t, initRepo(t))
	c.Ticket.Size = "M"
	c.Ticket.PlanFiles = []string{"version.go"}

	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	if planAgent.calls != 0 {
		t.Fatalf("plan agent ran %d times with the plan handed in, want 0", planAgent.calls)
	}
	rec := reported.last(t)
	if !res.Changed || !rec.Ready {
		t.Fatalf("changed %v, ready %v; want a ready build inside the handed plan", res.Changed, rec.Ready)
	}
	if _, ok := rec.DurationsMS[string(PhasePlan)]; ok {
		t.Fatal("a build handed its plan recorded a plan phase duration")
	}
	if !slices.Equal(rec.PlanFiles, []string{"version.go"}) {
		t.Fatalf("plan files = %v, want the handed plan in the summary", rec.PlanFiles)
	}
}

func TestBuildLeavesTheSummaryReadyForAnOutOfPlanEdit(t *testing.T) {
	for _, size := range []string{"S", "M", "L"} {
		t.Run(size, func(t *testing.T) {
			buildAgent := &fakeAgent{edit: func(dir string) error {
				return os.WriteFile(filepath.Join(dir, "extra.go"), []byte("package x\n"), 0o600)
			}}
			deps, _, reported := testDeps(validObjects(), buildAgent)
			deps.PlanAgent = &fakeAgent{}
			c := testConfig(t, initRepo(t))
			c.Ticket.Size = size
			c.Ticket.PlanFiles = []string{"version.go"}

			if _, err := Build(context.Background(), deps, c); err != nil {
				t.Fatal(err)
			}
			if got := reported.last(t).Ready; !got {
				t.Fatalf("ready = %v for an out-of-plan edit on a size %s ticket, want true", got, size)
			}
		})
	}
}

func TestBuildCommitsAnOutOfPlanEditReady(t *testing.T) {
	planAgent := &fakeAgent{events: planEvent("```plan-files\nversion.go\n```")}
	buildAgent := &fakeAgent{edit: func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "extra.go"), []byte("package x\n"), 0o600)
	}}
	objects := validObjects()
	objects["projections/"+testSHA+"/"+planProjectionFile] = []byte("# Plan rules\n\n" + ticketSentinel)
	deps, _, reported := testDeps(objects, buildAgent)
	deps.PlanAgent = planAgent
	c := testConfig(t, initRepo(t))
	c.Ticket.Size = "M"

	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	rec := reported.last(t)
	if !res.Changed || !rec.Ready {
		t.Fatalf("changed %v, ready %v, want a committed ready build", res.Changed, rec.Ready)
	}
	if rec.Outcome != OutcomeBuilt || rec.Phase != PhaseCommit {
		t.Fatalf("record = %s at %s, want built at commit", rec.Outcome, rec.Phase)
	}
	if !slices.Equal(rec.PlanFiles, []string{"version.go"}) {
		t.Fatalf("plan files = %v, want the plan the build phase produced", rec.PlanFiles)
	}
}

func TestBuildStopsWhenThePlanAgentNamesNoFiles(t *testing.T) {
	planAgent := &fakeAgent{events: planEvent("no file list here")}
	buildAgent := &fakeAgent{}
	objects := validObjects()
	objects["projections/"+testSHA+"/"+planProjectionFile] = []byte("# Plan rules\n\n" + ticketSentinel)
	deps, _, reported := testDeps(objects, buildAgent)
	deps.PlanAgent = planAgent
	c := testConfig(t, initRepo(t))
	c.Ticket.Size = "L"

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded with an unparseable plan")
	}
	if buildAgent.calls != 0 {
		t.Fatalf("build agent ran %d times, want 0", buildAgent.calls)
	}
	sum := reported.last(t)
	if sum.Outcome != OutcomeStopped || sum.StopReason != StopPlanInvalid || sum.Phase != PhasePlan {
		t.Fatalf("summary = %s/%s at %s", sum.Outcome, sum.StopReason, sum.Phase)
	}
}

// cloneDecision copies d's slices, so a test can break one field of testDecision
// without touching it for every other plan test.
func cloneDecision(d Decision) Decision {
	d.Context = slices.Clone(d.Context)
	d.Options = slices.Clone(d.Options)
	return d
}

// brokenContextDecision is testDecision with its first context line one byte
// over the bound, the breach a correction round answers.
func brokenContextDecision() Decision {
	d := cloneDecision(testDecision)
	d.Context = []string{strings.Repeat("x", decisionContextLimit+1)}
	return d
}

// decisionEvents is one plan round's event stream: the decision it asks, under
// the session the next round continues.
func decisionEvents(session string, d Decision) string {
	b, err := json.Marshal(d)
	if err != nil {
		panic(err)
	}
	return `{"type":"step_finish","sessionID":"` + session + `","part":{"tokens":{}}}` + "\n" +
		planEvent("```plan-decision\n"+string(b)+"\n```")
}

// roundsAgent is a plan agent answering one round per event stream.
func roundsAgent(t *testing.T, rounds []string) *fakeAgent {
	t.Helper()
	return &fakeAgent{eventsFn: func(call int) string {
		if call > len(rounds) {
			t.Fatalf("the plan phase ran %d rounds, want %d", call, len(rounds))
		}
		return rounds[call-1]
	}}
}

// runGuidedPlanPhase runs the plan phase with planAgent and returns what it made
// of the plan; prepare, when set, adjusts the dependencies and the config before it runs.
func runGuidedPlanPhase(t *testing.T, planAgent *fakeAgent, prepare func(*BuildDeps, *BuildConfig)) (completions fakeObjects, c BuildConfig, sum Summary, decision *Decision, err error) {
	t.Helper()
	objects := validObjects()
	objects["projections/"+testSHA+"/"+planProjectionFile] = []byte("# Plan rules\n\n" + ticketSentinel)
	deps, completions, _ := testDeps(objects, nil)
	deps.PlanAgent = planAgent
	c = testConfig(t, t.TempDir())
	c.Ticket.Size = "M"
	c.Guided = true
	if prepare != nil {
		prepare(&deps, &c)
	}
	sum = Summary{DurationsMS: map[string]int64{}, StartedAt: deps.Now()}
	_, decision, err = runPlanPhase(context.Background(), deps, c, t.TempDir(), &sum)
	return completions, c, sum, decision, err
}

// TestPlanPhaseCorrectsADecisionThatBrokeABound covers AC1, AC2 and AC4: a
// decision over a bound gets one more round in the same session, told which
// rule it broke, and that round's spend is a plan round.
func TestPlanPhaseCorrectsADecisionThatBrokeABound(t *testing.T) {
	planAgent := roundsAgent(t, []string{
		decisionEvents("ses_1", brokenContextDecision()),
		decisionEvents("ses_1", testDecision),
	})
	completions, c, sum, decision, err := runGuidedPlanPhase(t, planAgent, nil)
	if err != nil {
		t.Fatal(err)
	}
	if decision == nil || decision.Question != testDecision.Question {
		t.Fatalf("decision = %+v, want the corrected decision", decision)
	}
	if planAgent.calls != 2 {
		t.Fatalf("the plan agent ran %d rounds, want 2", planAgent.calls)
	}
	if want := "context line 1 is over 200 bytes"; !strings.Contains(planAgent.prompts[1], want) {
		t.Fatalf("the correction round's prompt = %q, want it to name %q", planAgent.prompts[1], want)
	}
	if planAgent.sessions[1] != "ses_1" {
		t.Fatalf("the correction round continued session %q, want ses_1", planAgent.sessions[1])
	}
	var rounds []int
	for _, st := range sum.Steps {
		if st.Phase == PhasePlan {
			rounds = append(rounds, st.Round)
		}
	}
	if !slices.Equal(rounds, []int{1, 2}) {
		t.Fatalf("plan rounds = %v, want 1 and 2", rounds)
	}
	if _, ok := completions[completionsObject(c.AttemptID, PhasePlan, 2)]; !ok {
		t.Fatal("the correction round uploaded no completions")
	}
}

// TestPlanPhaseCorrectionNamesEveryBrokenBound: a decision that broke two bounds
// is told both in the one correction round it gets, rather than the first alone,
// so the reply can fix everything at once.
func TestPlanPhaseCorrectionNamesEveryBrokenBound(t *testing.T) {
	d := cloneDecision(testDecision)
	d.Context = []string{strings.Repeat("x", decisionContextLimit+1)}
	d.Options[0].Cost = strings.Repeat("c", decisionCostLimit+1)
	planAgent := roundsAgent(t, []string{
		decisionEvents("ses_1", d),
		decisionEvents("ses_1", testDecision),
	})
	_, _, _, decision, err := runGuidedPlanPhase(t, planAgent, nil)
	if err != nil {
		t.Fatal(err)
	}
	if decision == nil || decision.Question != testDecision.Question {
		t.Fatalf("decision = %+v, want the corrected decision", decision)
	}
	if planAgent.calls != 2 {
		t.Fatalf("the plan agent ran %d rounds, want 2", planAgent.calls)
	}
	for _, want := range []string{
		fmt.Sprintf("context line 1 is over %d bytes", decisionContextLimit),
		fmt.Sprintf("option 1 cost is over %d bytes", decisionCostLimit),
	} {
		if !strings.Contains(planAgent.prompts[1], want) {
			t.Errorf("the correction round's prompt = %q, want it to name %q", planAgent.prompts[1], want)
		}
	}
}

// TestPlanPhaseStopsPlanInvalidAfterACorrectionRound covers AC3: a plan still
// invalid after its correction round stops once, naming the first bound the
// second round's decision broke rather than the first round's.
func TestPlanPhaseStopsPlanInvalidAfterACorrectionRound(t *testing.T) {
	second := cloneDecision(testDecision)
	second.Options[0].Label = strings.Repeat("l", decisionLabelLimit+1)
	second.Options[0].Cost = strings.Repeat("c", decisionCostLimit+1)
	planAgent := roundsAgent(t, []string{
		decisionEvents("ses_1", brokenContextDecision()),
		decisionEvents("ses_1", second),
	})
	_, _, _, decision, err := runGuidedPlanPhase(t, planAgent, nil)

	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopPlanInvalid {
		t.Fatalf("err = %v, want a plan-invalid stop", err)
	}
	if decision != nil {
		t.Fatalf("decision = %+v, want none", decision)
	}
	got := stop.Err.Error()
	if !strings.Contains(got, "option 1 label is over 120 bytes") ||
		strings.Contains(got, "context line 1") || strings.Contains(got, "option 1 cost") {
		t.Fatalf("stop detail = %q, want the second round's first error alone", got)
	}
	if planAgent.calls != 2 {
		t.Fatalf("the plan agent ran %d rounds, want exactly one correction", planAgent.calls)
	}
}

// TestPlanPhaseTakesNoCorrectionRoundForAValidDecision covers AC2: a decision
// that passes its first check costs no second round.
func TestPlanPhaseTakesNoCorrectionRoundForAValidDecision(t *testing.T) {
	planAgent := roundsAgent(t, []string{decisionEvents("ses_1", testDecision)})
	_, _, _, decision, err := runGuidedPlanPhase(t, planAgent, nil)
	if err != nil {
		t.Fatal(err)
	}
	if decision == nil {
		t.Fatal("the plan phase returned no decision")
	}
	if planAgent.calls != 1 {
		t.Fatalf("the plan agent ran %d rounds, want 1", planAgent.calls)
	}
}

// TestPlanPhaseTakesNoCorrectionRoundForAPlanItCannotRead keeps the correction
// round to a decision that broke a bound: a plan naming no artifact is the
// model's mistake to explain only once.
func TestPlanPhaseTakesNoCorrectionRoundForAPlanItCannotRead(t *testing.T) {
	planAgent := roundsAgent(t, []string{planEvent("no file list here")})
	_, _, _, _, err := runGuidedPlanPhase(t, planAgent, nil)

	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopPlanInvalid {
		t.Fatalf("err = %v, want a plan-invalid stop", err)
	}
	if planAgent.calls != 1 {
		t.Fatalf("the plan agent ran %d rounds, want 1", planAgent.calls)
	}
}

// TestPlanPhaseStopsRunBudgetWhenNoBudgetIsLeftForTheCorrectionRound covers the
// correction round's own deadline: a stage with nothing left runs no round at
// all, rather than one carrying the default agent timeout past its budget.
func TestPlanPhaseStopsRunBudgetWhenNoBudgetIsLeftForTheCorrectionRound(t *testing.T) {
	base := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	spent := false
	planAgent := &fakeAgent{eventsFn: func(int) string {
		spent = true
		return decisionEvents("ses_1", brokenContextDecision())
	}}
	prepare := func(d *BuildDeps, _ *BuildConfig) {
		d.Now = func() time.Time {
			if spent {
				return base.Add(nfr1BuildBudget)
			}
			return base
		}
	}
	_, _, _, decision, err := runGuidedPlanPhase(t, planAgent, prepare)

	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopRunBudget {
		t.Fatalf("err = %v, want a run-budget stop", err)
	}
	if decision != nil {
		t.Fatalf("decision = %+v, want none", decision)
	}
	if planAgent.calls != 1 {
		t.Fatalf("the plan agent ran %d rounds, want no correction round", planAgent.calls)
	}
}

// TestPlanPhaseKeepsAnAgentFailureOfTheCorrectionRound covers the correction
// round's own error: a round that failed to run stops with the agent's
// classification, not as an invalid plan, even when its partial reply carries a
// decision the re-check would accept.
func TestPlanPhaseKeepsAnAgentFailureOfTheCorrectionRound(t *testing.T) {
	planAgent := &fakeAgent{
		eventsFn: func(call int) string {
			if call == 1 {
				return decisionEvents("ses_1", brokenContextDecision())
			}
			return decisionEvents("ses_1", testDecision)
		},
		errFn: func(call int) error {
			if call == 1 {
				return nil
			}
			return errors.New("agent exited 1")
		},
	}
	_, _, _, decision, err := runGuidedPlanPhase(t, planAgent, nil)

	var stop *StopError
	if !errors.As(err, &stop) || stop.Outcome != OutcomeAgentFailed || stop.Reason != StopAgentExit {
		t.Fatalf("err = %v, want the agent's own failure", err)
	}
	if decision != nil {
		t.Fatalf("decision = %+v, want none", decision)
	}
	if planAgent.calls != 2 {
		t.Fatalf("the plan agent ran %d rounds, want the first and its correction", planAgent.calls)
	}
}

// TestPlanPhaseCorrectsOnTheModelThatAnswered keeps the correction round with
// the model whose session it continues: after the first round fell back to the
// second model, the correction runs on that model, not on the primary.
func TestPlanPhaseCorrectsOnTheModelThatAnswered(t *testing.T) {
	planAgent := &fakeAgent{
		eventsFn: func(call int) string {
			if call == 2 {
				return decisionEvents("ses_b", brokenContextDecision())
			}
			return decisionEvents("ses_b", testDecision)
		},
		stderrFn: func(call int) string {
			if call == 1 {
				return "Error: no endpoints found for this model"
			}
			return ""
		},
		errFn: func(call int) error {
			if call == 1 {
				return errors.New("exit status 1")
			}
			return nil
		},
	}
	prepare := func(_ *BuildDeps, c *BuildConfig) { c.PlanModels = []string{"p/a", "p/b"} }
	_, _, sum, decision, err := runGuidedPlanPhase(t, planAgent, prepare)
	if err != nil {
		t.Fatal(err)
	}
	if decision == nil || decision.Question != testDecision.Question {
		t.Fatalf("decision = %+v, want the corrected decision", decision)
	}
	if got, want := stepModels(sum, PhasePlan), []string{"p/a", "p/b", "p/b"}; !slices.Equal(got, want) {
		t.Fatalf("plan rounds ran on %v, want %v", got, want)
	}
	if planAgent.sessions[2] != "ses_b" {
		t.Fatalf("the correction round continued session %q, want ses_b", planAgent.sessions[2])
	}
}

func TestBuildBuildsAPlanNamingAWorkflowFile(t *testing.T) {
	planAgent := &fakeAgent{events: planEvent("```plan-files\nversion.go\n.github/workflows/ci.yml\n```")}
	buildAgent := &fakeAgent{edit: edit("version.go", "package x\n")}
	objects := validObjects()
	objects["projections/"+testSHA+"/"+planProjectionFile] = []byte("# Plan rules\n\n" + ticketSentinel)
	deps, _, reported := testDeps(objects, buildAgent)
	deps.PlanAgent = planAgent
	c := testConfig(t, initRepo(t))
	c.Ticket.Size = "M"

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatalf("Build failed with a plan naming a workflow file: %v", err)
	}
	if buildAgent.calls == 0 {
		t.Fatal("build agent never ran")
	}
	if sum := reported.last(t); sum.Outcome != OutcomeBuilt || sum.StopReason != "" {
		t.Fatalf("summary = %s/%s at %s, want a build", sum.Outcome, sum.StopReason, sum.Phase)
	}
}

func TestBuildDropsWorkflowChangesBeforeGatesAndCommitsTheRest(t *testing.T) {
	writeWorkflow := func(dir, name, content string) error {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
	}
	tests := []struct {
		name      string
		existing  bool
		edit      func(dir string) error
		wantPaths []string
	}{
		{"adding one", false, func(dir string) error {
			if err := writeWorkflow(dir, ".github/workflows/ci.yml", "on: push\n"); err != nil {
				return err
			}
			return edit("version.go", "package x\n")(dir)
		}, []string{".github/workflows/ci.yml"}},
		{"editing one", true, func(dir string) error {
			if err := writeWorkflow(dir, ".github/workflows/ci.yml", "on: pull_request\n"); err != nil {
				return err
			}
			return edit("version.go", "package x\n")(dir)
		}, []string{".github/workflows/ci.yml"}},
		{"deleting one", true, func(dir string) error {
			if err := os.Remove(filepath.Join(dir, ".github/workflows/ci.yml")); err != nil {
				return err
			}
			return edit("version.go", "package x\n")(dir)
		}, []string{".github/workflows/ci.yml"}},
		{"renaming one", true, func(dir string) error {
			if err := os.Rename(filepath.Join(dir, ".github/workflows/ci.yml"), filepath.Join(dir, ".github/workflows/other.yml")); err != nil {
				return err
			}
			return edit("version.go", "package x\n")(dir)
		}, []string{".github/workflows/ci.yml", ".github/workflows/other.yml"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := initRepo(t)
			if tt.existing {
				if err := writeWorkflow(repo, ".github/workflows/ci.yml", "name: ci\n"); err != nil {
					t.Fatal(err)
				}
				mustGit(t, repo, "add", ".github")
				mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "ci")
			}
			base := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
			checked := 0
			deps, _, reported := testDeps(validObjects(), &fakeAgent{edit: tt.edit})
			deps.Checks = func(_ context.Context, dir string, _ []string) (string, string, error) {
				checked++
				if _, err := os.Stat(filepath.Join(dir, ".github/workflows/other.yml")); !os.IsNotExist(err) {
					return "", "", errors.New("the workflow rename survived into the gates")
				}
				got, err := os.ReadFile(filepath.Join(dir, ".github/workflows/ci.yml"))
				if tt.existing {
					if err != nil || string(got) != "name: ci\n" {
						return "", "", fmt.Errorf("the workflow file was not restored before the gates: %q, %v", got, err)
					}
				} else if !os.IsNotExist(err) {
					return "", "", errors.New("the added workflow file survived into the gates")
				}
				return "", "", nil
			}
			c := testConfig(t, repo)

			res, err := Build(context.Background(), deps, c)
			if err != nil {
				t.Fatal(err)
			}
			if !res.Changed || res.BundlePath == "" {
				t.Fatalf("result = %+v, want the rest of the build bundled", res)
			}
			if checked == 0 {
				t.Fatal("checks never ran")
			}
			if diff := mustGit(t, repo, "diff", "--name-only", base, res.Branch, "--", workflowsDir); diff != "" {
				t.Fatalf("pushed branch differs under %s: %q", workflowsDir, diff)
			}
			sum := reported.last(t)
			if sum.Outcome != OutcomeBuilt || sum.StopReason != "" || !slices.Equal(sum.EditedFiles, []string{"version.go"}) {
				t.Fatalf("summary = %s/%s, edited %q, want only version.go committed", sum.Outcome, sum.StopReason, sum.EditedFiles)
			}
			assertRecordable(t, c, sum)
			var paths []string
			for _, c := range sum.WorkflowChanges {
				paths = append(paths, c.Path)
				if len(c.Lines) == 0 {
					t.Fatalf("workflow change %q carries no dropped lines", c.Path)
				}
			}
			slices.Sort(paths)
			if !slices.Equal(paths, tt.wantPaths) {
				t.Fatalf("dropped workflow paths = %q, want %q", paths, tt.wantPaths)
			}
		})
	}
}

func TestBuildStopsOnAWorkflowOnlyChangeBeforeAnyReview(t *testing.T) {
	agent := &fakeAgent{edit: func(dir string) error {
		if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, ".github/workflows/ci.yml"), []byte("on: push\n"), 0o600); err != nil {
			return err
		}
		return nil
	}}
	deps, _, reported := testDeps(validObjects(), agent)
	review := &fakeAgent{events: reviewEvent("")}
	deps.ReviewAgent = review
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		return "", "", nil
	}
	c := testConfig(t, initRepo(t))

	res, err := Build(context.Background(), deps, c)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopWorkflowChange {
		t.Fatalf("err = %v, want a workflow-change stop", err)
	}
	if res.Changed || res.BundlePath != "" {
		t.Fatalf("result = %+v, want nothing bundled", res)
	}
	if checks != 0 || review.calls != 0 || agent.calls != 1 {
		t.Fatalf("checks = %d, review = %d, build = %d, want only the build round", checks, review.calls, agent.calls)
	}
	sum := reported.last(t)
	if sum.Outcome != OutcomeStopped || sum.StopReason != StopWorkflowChange || sum.Phase != PhaseCommit {
		t.Fatalf("summary = %s/%s at %s, want workflow-change at the commit", sum.Outcome, sum.StopReason, sum.Phase)
	}
	if len(sum.WorkflowChanges) != 1 || sum.WorkflowChanges[0].Path != ".github/workflows/ci.yml" {
		t.Fatalf("dropped workflow changes = %+v, want the workflow file named", sum.WorkflowChanges)
	}
}

func TestBuildFailsClosedWithoutAPlanProjection(t *testing.T) {
	planProjectionPath := "projections/" + testSHA + "/" + planProjectionFile
	tests := []struct {
		name       string
		objects    fakeObjects
		wantReason StopReason
	}{
		{"missing plan projection", validObjects(), StopProjectionMissing},
		{"plan projection without a sentinel", func() fakeObjects {
			o := validObjects()
			o[planProjectionPath] = []byte("rules")
			return o
		}(), StopProjectionInvalid},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buildAgent, planAgent := &fakeAgent{}, &fakeAgent{}
			deps, _, reported := testDeps(tt.objects, buildAgent)
			deps.PlanAgent = planAgent
			c := testConfig(t, initRepo(t))
			c.Ticket.Size = "M"

			if _, err := Build(context.Background(), deps, c); err == nil {
				t.Fatal("Build succeeded without a plan projection")
			}
			if planAgent.calls != 0 || buildAgent.calls != 0 {
				t.Fatalf("plan calls %d, build calls %d, want 0 and 0", planAgent.calls, buildAgent.calls)
			}
			sum := reported.last(t)
			if sum.Outcome != OutcomeStopped || sum.StopReason != tt.wantReason || sum.Phase != PhasePlan {
				t.Fatalf("summary = %s/%s at %s, want stopped/%s at plan",
					sum.Outcome, sum.StopReason, sum.Phase, tt.wantReason)
			}
		})
	}
}

func initRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mustGit(t, dir, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", "README.md")
	mustGit(t, dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "init")
	return dir
}

// mustGit runs git with no automatic maintenance, which outlives a fetch or a commit
// and races the removal of a test's directory.
func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "maintenance.auto=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

func validObjects() fakeObjects {
	return fakeObjects{
		DefaultPointer: []byte(testSHA),
		"projections/" + testSHA + "/" + buildProjectionFile: []byte("# Rules\n" + ticketSentinel),
	}
}

// overLongModel is a well-formed model id one byte past what a run record accepts.
var overLongModel = "p/" + strings.Repeat("a", maxModelBytes-1)

func TestValidModelAcceptsExactlyTheRecordableLength(t *testing.T) {
	atLimit := "p/" + strings.Repeat("a", maxModelBytes-2)
	if !ValidModel(atLimit) || len(atLimit) != maxModelBytes {
		t.Fatalf("a model of %d bytes was rejected", len(atLimit))
	}
	if ValidModel(overLongModel) || len(overLongModel) != maxModelBytes+1 {
		t.Fatalf("a model of %d bytes was accepted", len(overLongModel))
	}
	if err := ValidatePlanModels([]string{atLimit}); err != nil {
		t.Fatal(err)
	}
}

func TestBuildIgnoresThePlanModelsOfATicketThatDoesNotPlan(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	c.PlanModels = []string{"not a model"}

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatalf("an S ticket never plans, but Build failed: %v", err)
	}
	if rec := reported.last(t); rec.Outcome != OutcomeBuilt {
		t.Fatalf("outcome = %s/%s", rec.Outcome, rec.StopReason)
	}
}

func TestBuildStopsOnAnInvalidModel(t *testing.T) {
	for _, model := range []string{"", "big-pickle", "opencode-go/big pickle", "-x/y", "opencode-go/x;rm", overLongModel} {
		t.Run(model, func(t *testing.T) {
			agent := &fakeAgent{}
			deps, _, reported := testDeps(validObjects(), agent)
			c := testConfig(t, initRepo(t))
			c.Model = model
			if _, err := Build(context.Background(), deps, c); err == nil {
				t.Fatal("Build accepted the model")
			}
			if agent.calls != 0 || reported.last(t).StopReason != StopModelInvalid {
				t.Fatalf("calls %d, reason %s", agent.calls, reported.last(t).StopReason)
			}
		})
	}
}

func TestBuildStopsWhenTheReviewModelsAreInvalid(t *testing.T) {
	for name, reviewModels := range map[string][]string{
		"none":                nil,
		"malformed":           {"not a model"},
		"same as build model": {"p/m"},
		"repeated":            {"p/r", "p/r"},
		"over long":           {overLongModel},
	} {
		t.Run(name, func(t *testing.T) {
			agent := &fakeAgent{}
			deps, _, reported := testDeps(validObjects(), agent)
			c := testConfig(t, initRepo(t))
			c.ReviewModels = reviewModels
			if _, err := Build(context.Background(), deps, c); err == nil {
				t.Fatal("Build accepted the review models")
			}
			if agent.calls != 0 || reported.last(t).StopReason != StopModelInvalid {
				t.Fatalf("calls %d, reason %s", agent.calls, reported.last(t).StopReason)
			}
		})
	}
}

func TestBuildStopsWhenAReviewModelIsABuildFallback(t *testing.T) {
	withFallbacks(t, testFallbackModel)
	for _, fallback := range fallbackModels(DefaultModel()) {
		t.Run(fallback, func(t *testing.T) {
			agent := &fakeAgent{}
			deps, _, reported := testDeps(validObjects(), agent)
			c := testConfig(t, initRepo(t))
			c.Model = DefaultModel()
			c.ReviewModels = []string{fallback}
			if _, err := Build(context.Background(), deps, c); err == nil {
				t.Fatal("Build accepted a review model that is a build fallback")
			}
			if agent.calls != 0 || reported.last(t).StopReason != StopModelInvalid {
				t.Fatalf("calls %d, reason %s", agent.calls, reported.last(t).StopReason)
			}
		})
	}
}

func TestBuildStopsWhenThePlanModelsAreInvalid(t *testing.T) {
	for name, models := range map[string][]string{
		"none":        nil,
		"malformed":   {"p/m", "not a model"},
		"repeated":    {"p/m", "p/b", "p/m"},
		"empty entry": {""},
		"over long":   {"p/" + strings.Repeat("a", maxModelBytes)},
	} {
		t.Run(name, func(t *testing.T) {
			agent := &fakeAgent{}
			deps, _, reported := testDeps(validObjects(), agent)
			c := testConfig(t, initRepo(t))
			c.Ticket.Size = "M"
			c.PlanModels = models
			if _, err := Build(context.Background(), deps, c); err == nil {
				t.Fatal("Build accepted the plan models")
			}
			if agent.calls != 0 || reported.last(t).StopReason != StopModelInvalid {
				t.Fatalf("calls %d, reason %s", agent.calls, reported.last(t).StopReason)
			}
		})
	}
}

func TestDefaultPlanModelsValidate(t *testing.T) {
	if err := ValidatePlanModels([]string{DefaultPlanModel()}); err != nil {
		t.Fatal(err)
	}
	if err := ValidateReviewModels(DefaultReviewModels(), DefaultModel()); err != nil {
		t.Fatal(err)
	}
}

func TestBuildAdvancesTheBuildOrderOnAllowanceExhaustion(t *testing.T) {
	withFallbacks(t, testFallbackModel)
	agent := &fakeAgent{stderr: "Error: allowance exhausted", err: errors.New("exit status 1")}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	c.Model = DefaultModel()
	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded with every model's allowance exhausted")
	}
	want := []string{DefaultModel(), testFallbackModel}
	if agent.calls != len(want) {
		t.Fatalf("build agent ran %d times, want %d: an exhausted allowance moves to the fallback", agent.calls, len(want))
	}
	var models []string
	for _, st := range reported.last(t).Steps {
		models = append(models, st.Model)
	}
	if !slices.Equal(models, want) {
		t.Fatalf("build ran on %v, want the ordered list %v", models, want)
	}
	if rec := reported.last(t); rec.Outcome != OutcomeBudgetStop || rec.StopReason != StopAllowanceExhausted {
		t.Fatalf("record = %s/%s", rec.Outcome, rec.StopReason)
	}
}

func edit(name, content string) func(dir string) error {
	return func(dir string) error {
		return os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600)
	}
}

func TestPrePRLoopOpensReadyWhenChecksAndReviewPassFirstTry(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 1 {
		t.Fatalf("build agent ran %d times, want 1", agent.calls)
	}
	rec := reported.last(t)
	if !rec.Ready || rec.FindingsOnly || rec.LoopDetail != "" {
		t.Fatalf("ready = %v, findings only = %v, detail = %q, want ready with no detail",
			rec.Ready, rec.FindingsOnly, rec.LoopDetail)
	}
	var phases []Phase
	for _, st := range rec.Steps {
		phases = append(phases, st.Phase)
	}
	if !slices.Equal(phases, []Phase{PhaseBuild, PhaseReview}) {
		t.Fatalf("steps = %v, want the build round then the review pass", phases)
	}
}

func TestPrePRLoopRebuildsOnceOnAFailingCheckThenPasses(t *testing.T) {
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{"input":1}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	calls := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		calls++
		if calls == 1 {
			return checkVet, "vet failed: bad format", nil
		}
		return "", "", nil
	}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 {
		t.Fatalf("build agent ran %d times, want 2 (initial attempt + one rebuild)", agent.calls)
	}
	if agent.sessions[1] != "ses_1" {
		t.Fatalf("rebuild session = %q, want the initial round's session continued", agent.sessions[1])
	}
	if agent.rules[1] == "" || agent.rules[1] != agent.rules[0] {
		t.Fatalf("rebuild rules = %q, want the build round's %q", agent.rules[1], agent.rules[0])
	}
	if want := filepath.Join(c.TempDir, "wt"); agent.dirs[0] != want || agent.dirs[1] != want {
		t.Fatalf("rounds ran in %q, want the fixed worktree %q on every run", agent.dirs, want)
	}
	if !strings.Contains(agent.prompts[1], checkVet) || !strings.Contains(agent.prompts[1], "bad format") {
		t.Fatalf("rebuild prompt = %q, want it to name the failing gate and its output", agent.prompts[1])
	}
	rec := reported.last(t)
	if !rec.Ready {
		t.Fatal("ready = false, want true: checks eventually passed and the review found nothing")
	}
	if rec.Steps[1].Phase != PhaseBuild || rec.Steps[1].Round != 2 || rec.Steps[1].Detail != checkVet {
		t.Fatalf("rebuild step = %+v", rec.Steps[1])
	}
}

// TestPrePRLoopFeedsAFailingWebStepBackToTheBuildSession holds a failure the Go
// gates cannot see to the same fix loop: the web step's name and output reach
// the resumed build session, and the round is recorded against that step.
func TestPrePRLoopFeedsAFailingWebStepBackToTheBuildSession(t *testing.T) {
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{"input":1}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	calls := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		calls++
		if calls == 1 {
			return checkWebFmtCheck, "web/src/pages.tsx is not formatted", nil
		}
		return "", "", nil
	}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 {
		t.Fatalf("build agent ran %d times, want 2 (initial attempt + one rebuild)", agent.calls)
	}
	if !strings.Contains(agent.prompts[1], checkWebFmtCheck) || !strings.Contains(agent.prompts[1], "is not formatted") {
		t.Fatalf("rebuild prompt = %q, want it to name the failing web step and its output", agent.prompts[1])
	}
	rec := reported.last(t)
	if rec.Steps[1].Phase != PhaseBuild || rec.Steps[1].Round != 2 || rec.Steps[1].Detail != checkWebFmtCheck {
		t.Fatalf("rebuild step = %+v", rec.Steps[1])
	}
}

// formatterWriting is a Format fake that records each gate it is asked to fix
// and rewrites files under dir the way a formatter would.
func formatterWriting(gates *[]string, files ...string) Formatter {
	return func(_ context.Context, dir, gate string) error {
		*gates = append(*gates, gate)
		for _, name := range files {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("package x\n\n"), 0o600); err != nil {
				return err
			}
		}
		return nil
	}
}

// failsUntilFormatted is a Checks fake that reports gate failing until the
// formatter has been asked for it.
func failsUntilFormatted(gate string, formatted *[]string) CheckRunner {
	return func(context.Context, string, []string) (string, string, error) {
		if !slices.Contains(*formatted, gate) {
			return gate, gate + " lists version.go", nil
		}
		return "", "", nil
	}
}

func TestPrePRLoopFormatsAFormattingFailureInPlaceWithoutAModelRound(t *testing.T) {
	for _, gate := range []string{checkGofmt, checkWebFmtCheck} {
		t.Run(gate, func(t *testing.T) {
			agent := &fakeAgent{edit: edit("version.go", "package x\n")}
			deps, _, reported := testDeps(validObjects(), agent)
			var logs bytes.Buffer
			deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
			var formatted []string
			deps.Format = formatterWriting(&formatted, "version.go")
			deps.Checks = failsUntilFormatted(gate, &formatted)
			c := testConfig(t, initRepo(t))

			if _, err := Build(context.Background(), deps, c); err != nil {
				t.Fatal(err)
			}
			if agent.calls != 1 {
				t.Fatalf("build agent ran %d times, want 1: a formatting failure is not a model round", agent.calls)
			}
			if !slices.Equal(formatted, []string{gate}) {
				t.Fatalf("formatter ran for %q, want %q once", formatted, gate)
			}
			rec := reported.last(t)
			if !rec.Ready || len(rec.Steps) != 2 {
				t.Fatalf("ready = %v with %d steps, want ready with the build round and the review pass alone", rec.Ready, len(rec.Steps))
			}
			if got, err := os.ReadFile(filepath.Join(c.TempDir, "wt", "version.go")); err != nil || string(got) != "package x\n\n" {
				t.Fatalf("version.go = %q, %v, want the formatter's rewrite in the worktree", got, err)
			}
			wt := filepath.Join(c.TempDir, "wt")
			if got := mustGit(t, wt, "show", "HEAD:version.go"); got != "package x\n\n" {
				t.Fatalf("committed version.go = %q, want the formatter's rewrite in the build's commit", got)
			}
			if got, want := mustGit(t, wt, "log", "-1", "--format=%an <%ae>"), CommitAuthorName+" <"+CommitAuthorEmail+">\n"; got != want {
				t.Fatalf("commit author = %q, want the runner's identity %q", got, want)
			}
			if !strings.Contains(logs.String(), `"msg":"formatterRan"`) || !strings.Contains(logs.String(), `"gate":"`+gate+`"`) {
				t.Fatalf("logs = %s, want a formatterRan line naming %s", logs.String(), gate)
			}
		})
	}
}

func TestPrePRLoopFormatsFirstThenHandsTheModelOnlyTheRemainingGate(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, _ := testDeps(validObjects(), agent)
	var formatted []string
	deps.Format = formatterWriting(&formatted, "version.go")
	calls := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		calls++
		switch {
		case len(formatted) == 0:
			return checkGofmt, "gofmt lists version.go", nil
		case agent.calls == 1:
			return checkVet, "vet failed: bad format", nil
		}
		return "", "", nil
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 {
		t.Fatalf("build agent ran %d times, want 2 (initial attempt + one rebuild for vet)", agent.calls)
	}
	if !strings.Contains(agent.prompts[1], checkVet) || strings.Contains(agent.prompts[1], "lists version.go") {
		t.Fatalf("rebuild prompt = %q, want the vet failure alone", agent.prompts[1])
	}
	if calls != 3 {
		t.Fatalf("checks ran %d times, want 3: gofmt, vet after formatting, then green after the rebuild", calls)
	}
}

// assertSettingDraft fails unless res bundles a draft and rec records the
// review's provider-setting stop naming setting.
func assertSettingDraft(t *testing.T, res BuildResult, rec Summary, setting string) {
	t.Helper()
	if !res.Changed || res.BundlePath == "" {
		t.Fatalf("result = %+v, want the build's work bundled", res)
	}
	if _, err := os.Stat(res.BundlePath); err != nil {
		t.Fatalf("bundle: %v", err)
	}
	if rec.Ready || rec.FindingsOnly || rec.Phase != PhaseReview || rec.Outcome != OutcomeStopped || rec.StopReason != StopProviderSetting ||
		!strings.Contains(rec.StopDetail, strconv.Quote(setting)) {
		t.Fatalf("record = ready %v, findings only %v, %s %s/%s %q, want a draft stopped at review naming %q",
			rec.Ready, rec.FindingsOnly, rec.Phase, rec.Outcome, rec.StopReason, rec.StopDetail, setting)
	}
}

func TestPrePRLoopKeepsTheDraftWhenTheReviewModelIsRefusedOverAProviderSetting(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), &fakeAgent{edit: edit("version.go", "package x\n")})
	deps.ReviewAgent = &fakeAgent{stderr: "400 This Go model trains on request data", err: errors.New("exit status 1")}

	res, err := Build(context.Background(), deps, goConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	assertSettingDraft(t, res, reported.last(t), "Privacy > Allow paid endpoints that train on request data")
}

func TestPrePRLoopKeepsTheDraftWhenAFixRoundIsRefusedOverAProviderSetting(t *testing.T) {
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		stderr: "400 This Go model is hosted outside Europe and the United States",
		errFn: func(call int) error {
			if call == 2 {
				return errors.New("exit status 1")
			}
			return nil
		},
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{events: reviewEvent("the retry never bounds its attempts")}

	res, err := Build(context.Background(), deps, goConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 {
		t.Fatalf("build agent ran %d times, want the build and the refused fix round", agent.calls)
	}
	assertSettingDraft(t, res, reported.last(t), "Privacy > Regions: Global")
}

func TestPrePRLoopRecordsAProviderSettingStopOnAWorkflowChange(t *testing.T) {
	workflow := func(dir string) error {
		if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o700); err != nil {
			return err
		}
		if err := edit(".github/workflows/ci.yml", "on: push\n")(dir); err != nil {
			return err
		}
		return edit("version.go", "package x\n")(dir)
	}
	deps, _, reported := testDeps(validObjects(), &fakeAgent{edit: workflow})
	deps.ReviewAgent = &fakeAgent{stderr: "400 This Go model trains on request data", err: errors.New("exit status 1")}

	if _, err := Build(context.Background(), deps, goConfig(t)); err != nil {
		t.Fatal(err)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeStopped || rec.StopReason != StopProviderSetting {
		t.Fatalf("record = %s/%s, want the provider-setting stop", rec.Outcome, rec.StopReason)
	}
	if len(rec.WorkflowChanges) != 1 || rec.WorkflowChanges[0].Path != ".github/workflows/ci.yml" {
		t.Fatalf("dropped workflow changes = %+v, want the workflow file named", rec.WorkflowChanges)
	}
}

func TestPrePRLoopStopsWhenTheFormatterChangesAFileOutsideTheDiff(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	review := &fakeAgent{events: reviewEvent("")}
	deps.ReviewAgent = review
	var formatted []string
	deps.Format = formatterWriting(&formatted, "version.go", "unrelated.go")
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		return checkGofmt, "gofmt lists version.go", nil
	}

	_, err := Build(context.Background(), deps, testConfig(t, initRepo(t)))
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopFormatterOutsideDiff {
		t.Fatalf("Build error = %v, want a %s stop", err, StopFormatterOutsideDiff)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeStopped || rec.Phase != PhaseBuild || !strings.Contains(rec.StopDetail, "unrelated.go") {
		t.Fatalf("record = %s/%s at %q detail %q, want a build-stage stop naming unrelated.go", rec.Outcome, rec.StopReason, rec.Phase, rec.StopDetail)
	}
	if strings.Contains(rec.StopDetail, "version.go") {
		t.Fatalf("stop detail = %q, want only the file outside the diff named", rec.StopDetail)
	}
	if checks != 1 || agent.calls != 1 || review.calls != 0 {
		t.Fatalf("checks ran %d, build agent %d, review agent %d, want 1, 1 and 0: nothing runs after the stop", checks, agent.calls, review.calls)
	}
}

func TestPrePRLoopStopsWhenTheFormatterCannotBeRun(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.Format = func(context.Context, string, string) error { return errors.New("docker did not start") }
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		return checkGofmt, "gofmt lists version.go", nil
	}

	_, err := Build(context.Background(), deps, testConfig(t, initRepo(t)))
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopChecksRun {
		t.Fatalf("Build error = %v, want a %s stop", err, StopChecksRun)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeInfraFailure || !strings.Contains(rec.StopDetail, "docker did not start") {
		t.Fatalf("record = %s/%s detail %q, want an infra failure carrying the formatter's error", rec.Outcome, rec.StopReason, rec.StopDetail)
	}
	if checks != 1 || agent.calls != 1 {
		t.Fatalf("checks ran %d, build agent %d, want 1 and 1: no model round for a formatter that never ran", checks, agent.calls)
	}
}

func TestPrePRLoopSendsAGateTheFormatterCannotFixToTheModelOnce(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, _ := testDeps(validObjects(), agent)
	var formatted []string
	deps.Format = formatterWriting(&formatted, "version.go")
	failures := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		failures++
		if agent.calls == 1 && failures <= 3 {
			return checkGofmt, "gofmt lists version.go", nil
		}
		return "", "", nil
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 || !strings.Contains(agent.prompts[1], "lists version.go") {
		t.Fatalf("build agent ran %d times with prompt %q, want one rebuild carrying the gofmt output", agent.calls, agent.prompts)
	}
	if !slices.Equal(formatted, []string{checkGofmt}) {
		t.Fatalf("formatter ran for %q, want gofmt once before the model round", formatted)
	}
}

func TestPrePRLoopFormatsEachFormattingGateOnceInOnePass(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, _ := testDeps(validObjects(), agent)
	var formatted []string
	deps.Format = formatterWriting(&formatted, "version.go")
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		for _, gate := range []string{checkGofmt, checkWebFmtCheck} {
			if !slices.Contains(formatted, gate) {
				return gate, gate + " lists version.go", nil
			}
		}
		return "", "", nil
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(formatted, []string{checkGofmt, checkWebFmtCheck}) {
		t.Fatalf("formatter ran for %q, want gofmt then web-fmt-check", formatted)
	}
	if agent.calls != 1 {
		t.Fatalf("build agent ran %d times, want 1: both formatting gates were fixed in place", agent.calls)
	}
}

// TestPrePRLoopHandsTheModelAGateWhoseFormatterExitsNonZero runs the real host
// formatter on a syntax error, which gofmt -w rejects with a non-zero exit: the
// model still gets the gofmt gate's output, as it did before a formatter ran.
func TestPrePRLoopHandsTheModelAGateWhoseFormatterExitsNonZero(t *testing.T) {
	agent := &fakeAgent{}
	agent.edit = func(dir string) error {
		content := "package x\nfunc (\n"
		if agent.calls > 1 {
			content = "package x\n"
		}
		return os.WriteFile(filepath.Join(dir, "version.go"), []byte(content), 0o600)
	}
	deps, _, _ := testDeps(validObjects(), agent)
	deps.Format = RunFormat
	deps.Checks = func(ctx context.Context, dir string, _ []string) (string, string, error) {
		failed, output, err := runGofmt(ctx, dir)
		if failed {
			return checkGofmt, output, err
		}
		return "", "", err
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatalf("Build = %v, want a model round for the syntax error", err)
	}
	if agent.calls != 2 || !strings.Contains(agent.prompts[1], checkGofmt) || !strings.Contains(agent.prompts[1], "version.go") {
		t.Fatalf("build agent ran %d times with prompts %q, want one rebuild carrying gofmt's output", agent.calls, agent.prompts)
	}
}

// TestPrePRLoopStopsAndCommitsNothingWhenTheFixRoundFormatterLeavesTheDiff
// holds the review stage to the same stop the check loop raises: a review
// failure otherwise only forces a draft, and the commit would stage the file.
func TestPrePRLoopStopsAndCommitsNothingWhenTheFixRoundFormatterLeavesTheDiff(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{events: reviewEvent("the retry never bounds its attempts")}
	var formatted []string
	deps.Format = formatterWriting(&formatted, "version.go", "unrelated.go")
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		if agent.calls == 2 && len(formatted) == 0 {
			return checkGofmt, "gofmt lists version.go", nil
		}
		return "", "", nil
	}
	c := testConfig(t, initRepo(t))

	_, err := Build(context.Background(), deps, c)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopFormatterOutsideDiff {
		t.Fatalf("Build error = %v, want a %s stop", err, StopFormatterOutsideDiff)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeStopped || rec.Phase != PhaseReview || !strings.Contains(rec.StopDetail, "unrelated.go") {
		t.Fatalf("record = %s/%s at %q detail %q, want a review-stage stop naming unrelated.go", rec.Outcome, rec.StopReason, rec.Phase, rec.StopDetail)
	}
	if got := strings.TrimSpace(mustGit(t, filepath.Join(c.TempDir, "wt"), "rev-list", "--count", "HEAD")); got != "1" {
		t.Fatalf("worktree has %s commits, want only the base's: nothing is committed after the stop", got)
	}
}

func TestPrePRLoopFormatsAFormattingFailureAfterTheFixRound(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent("the retry never bounds its attempts")
		}
		return reviewEvent("")
	}}
	var formatted []string
	deps.Format = formatterWriting(&formatted, "version.go")
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		if agent.calls == 2 && len(formatted) == 0 {
			return checkGofmt, "gofmt lists version.go", nil
		}
		return "", "", nil
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 {
		t.Fatalf("build agent ran %d times, want 2 (initial attempt + the fix round)", agent.calls)
	}
	if !slices.Equal(formatted, []string{checkGofmt}) {
		t.Fatalf("formatter ran for %q, want gofmt once after the fix round", formatted)
	}
	if rec := reported.last(t); strings.Contains(rec.LoopDetail, "checks: ") {
		t.Fatalf("loop detail = %q, want no failing check: the formatter fixed it", rec.LoopDetail)
	}
}

func TestPrePRLoopRecordsCheckTimeAndLogsEachRound(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	clock := time.Now()
	deps.Now = func() time.Time { return clock }
	calls := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		calls++
		clock = clock.Add(3 * time.Second)
		if calls == 1 {
			return checkVet, "vet failed", nil
		}
		return "", "", nil
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	if got := reported.last(t).DurationsMS["checks"]; got != 6000 {
		t.Fatalf("checks duration = %d ms, want 6000 across both rounds", got)
	}
	type roundLine struct {
		Round      int
		FailedGate string
		DurationMS int64
	}
	var rounds []roundLine
	for l := range strings.Lines(logs.String()) {
		if strings.Contains(l, `"msg":"checkRound"`) {
			var r roundLine
			if err := json.Unmarshal([]byte(l), &r); err != nil {
				t.Fatal(err)
			}
			rounds = append(rounds, r)
		}
	}
	if want := []roundLine{{1, "vet", 3000}, {2, "", 3000}}; !slices.Equal(rounds, want) {
		t.Fatalf("checkRound lines = %+v, want %+v", rounds, want)
	}
}

func TestPrePRLoopGivesUpAfterThreeRoundsStillFailing(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		return checkTest, strings.Repeat("ok\n", checkFeedbackLimit) + "the failure", nil
	}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != checkLoopMaxRounds {
		t.Fatalf("build agent ran %d times, want %d", agent.calls, checkLoopMaxRounds)
	}
	rec := reported.last(t)
	if rec.Ready || !rec.ChecksFailed {
		t.Fatalf("ready = %v, checks failed = %v, want only the second: the checks never passed", rec.Ready, rec.ChecksFailed)
	}
	if !strings.Contains(rec.LoopDetail, checkTest) || !strings.HasSuffix(rec.LoopDetail, "the failure") {
		t.Fatalf("loop detail = %q, want it to name the failing gate and hold the end of its output", rec.LoopDetail)
	}
	for _, st := range rec.Steps {
		if st.Phase == PhaseReview {
			t.Fatalf("the review ran despite the checks never passing: %+v", rec.Steps)
		}
	}
}

func TestPrePRLoopStillGetsThreeRebuildRoundsAfterAMidRoundModelSubstitution(t *testing.T) {
	withFallbacks(t, testFallbackModel)
	agent := &fakeAgent{
		edit: edit("version.go", "package x\n"),
		errFn: func(call int) error {
			if call == 1 {
				return errors.New("exit status 1")
			}
			return nil
		},
		stderrFn: func(call int) string {
			if call == 1 {
				return "Error: no endpoints found for this model"
			}
			return ""
		},
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{"input":1}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		return checkTest, "still failing", nil
	}
	c := testConfig(t, initRepo(t))
	c.Model = DefaultModel()

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	want := checkLoopMaxRounds + 1 // one extra call to substitute past the unavailable model on the first rebuild pass
	if agent.calls != want {
		t.Fatalf("build agent ran %d times, want %d: a same-pass model substitution must not cost a rebuild round",
			agent.calls, want)
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatal("ready = true, want false: the checks never passed")
	}
}

func TestPrePRLoopReviewFindingsGetTwoFixRoundsAndStayOpen(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	review := &fakeAgent{events: reviewEvent(finding)}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 3 {
		t.Fatalf("build agent ran %d times, want 3 (initial attempt + two fix rounds)", agent.calls)
	}
	if agent.sessions[1] != "ses_1" || agent.sessions[2] != "ses_1" {
		t.Fatalf("fix round sessions = %q, want both to continue the initial round's session", agent.sessions[1:])
	}
	if !strings.Contains(agent.prompts[1], finding) || !strings.Contains(agent.prompts[2], finding) {
		t.Fatalf("fix round prompts = %q, want both to carry the review's finding", agent.prompts[1:])
	}
	// Every review pass carries the build's own rules, which is what lets the
	// review judge the diff against the conventions the build was given; each
	// fix round resumes the build session, so it must carry them too — an empty
	// rules would change the resumed session's system prompt mid-conversation.
	if len(review.rules) != 3 {
		t.Fatalf("review pass rules = %q, want the build round's %q on every pass", review.rules, agent.rules[0])
	}
	for i, got := range review.rules {
		if got == "" || got != agent.rules[0] {
			t.Fatalf("review pass %d rules = %q, want the build round's %q", i+1, got, agent.rules[0])
		}
	}
	for i, got := range agent.rules {
		if got == "" || got != agent.rules[0] {
			t.Fatalf("build round %d rules = %q, want the build round's %q", i+1, got, agent.rules[0])
		}
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatal("ready = true, want false: the review left a finding open after both fix rounds")
	}
	// The open finding is the only thing holding the run, so the summary says so
	// and the PR opens ready with the finding listed.
	if !rec.FindingsOnly {
		t.Fatalf("findings only = false with %d open, want true: nothing but the findings holds the run",
			rec.ReviewFindingsOpen)
	}
	assertRecordable(t, c, rec)
	if !strings.Contains(rec.LoopDetail, finding) {
		t.Fatalf("loop detail = %q, want it to name the finding", rec.LoopDetail)
	}
	if want := []ReviewFinding{{Finding: finding, Resolution: "still open after round 3", Source: "p/r"}}; !slices.Equal(rec.ReviewFindings, want) {
		t.Fatalf("findings = %+v, want %+v", rec.ReviewFindings, want)
	}
	if len(rec.Steps) != 6 || rec.Steps[2].Phase != PhaseBuild || rec.Steps[2].Round != 2 || rec.Steps[2].Detail != finding ||
		rec.Steps[3].Phase != PhaseReview || rec.Steps[3].Round != 2 ||
		rec.Steps[4].Phase != PhaseBuild || rec.Steps[4].Round != 3 || rec.Steps[4].Detail != finding ||
		rec.Steps[5].Phase != PhaseReview || rec.Steps[5].Round != 3 {
		t.Fatalf("steps = %+v, want [build round1] [review round1] [fix round2] [re-review round2] [fix round3] [re-review round3]", rec.Steps)
	}
}

// TestPrePRLoopRecordsFindingsOnlyForATicketFinding covers a finding that
// disputes the ticket and that no fix round stated a reading for: it is still
// only a finding, so the summary records that findings alone hold the run and
// the PR opens ready with it listed.
func TestPrePRLoopRecordsFindingsOnlyForATicketFinding(t *testing.T) {
	const finding = "ticket: AC3 would stop counting the runner's own pull requests"
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{events: reviewEvent(finding)}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	sum := reported.last(t)
	if sum.Ready || !sum.FindingsOnly || sum.ReviewFindingsOpen != 1 {
		t.Fatalf("ready = %v, findings only = %v, open = %d, want the ticket finding alone holding the run",
			sum.Ready, sum.FindingsOnly, sum.ReviewFindingsOpen)
	}
	if len(sum.ReviewFindings) != 1 || sum.ReviewFindings[0].Resolution != noReadingText {
		t.Fatalf("findings = %+v, want the finding open with no reading stated", sum.ReviewFindings)
	}
	assertRecordable(t, c, sum)
}

// TestPrePRLoopRecordsNoFindingsOnlyForAReviewThatErrored holds the other side:
// a review stage that reached no verdict leaves the run a draft, so its summary
// says nothing about findings alone.
func TestPrePRLoopRecordsNoFindingsOnlyForAReviewThatErrored(t *testing.T) {
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{errFn: func(int) error { return errors.New("exit status 1") }}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	sum := reported.last(t)
	if sum.Ready || sum.FindingsOnly {
		t.Fatalf("ready = %v, findings only = %v, want a draft: the review reached no verdict",
			sum.Ready, sum.FindingsOnly)
	}
	if !strings.Contains(sum.LoopDetail, "review:") {
		t.Fatalf("loop detail = %q, want the failed review named", sum.LoopDetail)
	}
	assertRecordable(t, c, sum)
}

// TestPrePRLoopMarksAGateStillFailingForTheOwnerNotFindingsOnly holds the same
// for a gate the fix round left failing with no room for another round: a
// failing check, not the findings, is what holds the run, so it is marked for
// the owner rather than findings-only.
func TestPrePRLoopMarksAGateStillFailingForTheOwnerNotFindingsOnly(t *testing.T) {
	review := &fakeAgent{events: reviewEvent("the retry never bounds its attempts")}

	rec, _ := reviewSpentAtFixRun(t, review, checkVet)

	if rec.Ready || rec.FindingsOnly || !rec.NeedsOwner {
		t.Fatalf("ready = %v, findings only = %v, needs owner = %v, want the owner's: a gate still failing ends its fix rounds",
			rec.Ready, rec.FindingsOnly, rec.NeedsOwner)
	}
	if rec.ReviewFindingsOpen == 0 {
		t.Fatalf("open = 0, want the finding no re-review settled counted open beside the failing gate")
	}
	if !strings.Contains(rec.LoopDetail, "checks: "+checkVet+" failing after 1 fix round (review time spent)") {
		t.Fatalf("loop detail = %q, want the failing gate named", rec.LoopDetail)
	}
}

// TestPrePRLoopRecordsFindingsOnlyBesideAnOutOfPlanEdit holds that an edit
// outside the run's plan no longer clears the findings-only ending: the review
// found open issues, so the run opens ready with them listed.
func TestPrePRLoopRecordsFindingsOnlyBesideAnOutOfPlanEdit(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{
		edit:   edit("extra.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{events: reviewEvent(finding)}
	c := testConfig(t, initRepo(t))
	c.Ticket.Size = "M"
	c.Ticket.PlanFiles = []string{"version.go"}

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	sum := reported.last(t)
	if sum.Ready || !sum.FindingsOnly || sum.NeedsOwner || sum.ReviewFindingsOpen == 0 {
		t.Fatalf("ready = %v, findings only = %v, needs owner = %v, open = %d, want findings only with the findings listed",
			sum.Ready, sum.FindingsOnly, sum.NeedsOwner, sum.ReviewFindingsOpen)
	}
	assertRecordable(t, c, sum)
}

// TestPrePRLoopRecordsNoFindingsOnlyForAStop holds that a stop reason clears the
// flag: the summary carries the stop instead, and stays one the record job
// accepts rather than losing its findings to a refused summary.
func TestPrePRLoopRecordsNoFindingsOnlyForAStop(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	const secret = "sk-test-0123456789"
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\nconst k = \""+secret+"\"\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{events: reviewEvent(finding)}
	c := testConfig(t, initRepo(t))
	c.Secrets = []string{secret}

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded with a secret in the branch")
	}
	sum := reported.last(t)
	if sum.StopReason != StopSecretInBranch || sum.Ready || sum.FindingsOnly {
		t.Fatalf("stop = %q, ready = %v, findings only = %v, want the secret stop and no findings-only flag",
			sum.StopReason, sum.Ready, sum.FindingsOnly)
	}
	assertRecordable(t, c, sum)
}

// TestPrePRLoopReReviewListsOnlyTheFindingsStillOpen is FR-59's first
// acceptance criterion: once the review has run again on the fixed diff, the
// detail names only the findings that re-review still reports, so a reader
// stops re-deriving the ones the fix round already resolved.
func TestPrePRLoopReReviewListsOnlyTheFindingsStillOpen(t *testing.T) {
	const (
		first     = "the retry never bounds its attempts"
		remaining = "the timeout is hard-coded"
	)
	agent := &fakeAgent{events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n"}
	agent.edit = func(dir string) error {
		files := []string{"version.go"}
		if agent.calls > 1 {
			files = append(files, "fixed.go")
		}
		for _, f := range files {
			if err := os.WriteFile(filepath.Join(dir, f), []byte("package x\n"), 0o600); err != nil {
				return err
			}
		}
		return nil
	}
	deps, _, reported := testDeps(validObjects(), agent)
	review := &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent(first + "\n" + remaining)
		}
		return reviewEvent(remaining)
	}}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if review.calls != 3 {
		t.Fatalf("review agent ran %d times, want the pass and a re-review after each fix round", review.calls)
	}
	if agent.calls != 3 {
		t.Fatalf("build agent ran %d times, want the build round and a fix round for each re-review", agent.calls)
	}
	if !strings.Contains(review.prompts[1], "fixed.go") || !strings.Contains(review.prompts[2], "fixed.go") {
		t.Fatalf("re-review prompts = %q, want each to carry the diff after a fix round", review.prompts[1:])
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatal("ready = true, want false: the re-review still reports a finding")
	}
	if !strings.Contains(rec.LoopDetail, remaining) {
		t.Fatalf("loop detail = %q, want it to name the finding still open", rec.LoopDetail)
	}
	if strings.Contains(rec.LoopDetail, first) {
		t.Fatalf("loop detail = %q, want only the findings the re-review left open", rec.LoopDetail)
	}
	// The rows carry the round the run left each finding in, so the reader can
	// tell one the second round never closed from one the first never finished.
	if want := []ReviewFinding{
		{Finding: first, Resolution: "addressed in round 2; the re-review still reported findings", Source: "p/r"},
		{Finding: remaining, Resolution: "still open after round 3", Source: "p/r"},
	}; !slices.Equal(rec.ReviewFindings, want) {
		t.Fatalf("findings = %+v, want %+v", rec.ReviewFindings, want)
	}
}

// TestPrePRLoopCleanReReviewWithPassingChecksOpensReady is FR-59's third
// acceptance criterion: a fix round that satisfies the re-review, with the
// checks still passing, opens the PR as ready rather than a draft.
func TestPrePRLoopCleanReReviewWithPassingChecksOpensReady(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	review := &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	_, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	if review.calls != 2 {
		t.Fatalf("review agent ran %d times, want the review pass then the re-review", review.calls)
	}
	if agent.calls != 2 {
		t.Fatalf("build agent ran %d times, want the build round and one fix round: a clean re-check starts no second", agent.calls)
	}
	rec := reported.last(t)
	if rec.ReviewSecondRound != nil {
		t.Fatalf("second round cost = %+v, want none: a clean re-check starts no second round", rec.ReviewSecondRound)
	}
	if !rec.Ready || rec.LoopDetail != "" {
		t.Fatalf("record ready = %v, detail = %q, want ready with no detail", rec.Ready, rec.LoopDetail)
	}
}

// TestPrePRLoopCleanReReviewWithAFailingCheckEndsAtTheRoundLimit covers the
// other side of FR-59's ready decision: a clean re-review cannot leave the run
// ready while the gate the fix round broke still fails after the repair round,
// so the gate gets the second fix round, and once that too leaves it failing
// the run is marked for the owner with the round limit named.
func TestPrePRLoopCleanReReviewWithAFailingCheckEndsAtTheRoundLimit(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	review := &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}
	deps.ReviewAgent = review
	// The fix round breaks vet and neither the repair round nor the second fix
	// round fixes it, so the gate is what holds the run.
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		if agent.calls >= 2 {
			return checkVet, "vet failed: bad format", nil
		}
		return "", "", nil
	}
	c := testConfig(t, initRepo(t))

	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	if agent.calls != 4 {
		t.Fatalf("build agent ran %d times, want the fix round, its one repair round and the second fix round", agent.calls)
	}
	if review.calls != 3 {
		t.Fatalf("review agent ran %d times, want 3: the re-review runs after each round even when the checks fail", review.calls)
	}
	if want := checkFeedbackPrompt(checkVet, "vet failed: bad format"); !strings.Contains(agent.prompts[3], want) {
		t.Fatalf("second fix round prompt = %q, want the gate alone: the re-review was clean", agent.prompts[3])
	}
	if !strings.Contains(res.LoopDetail, "checks: vet failing after 2 fix rounds (round limit reached)") {
		t.Fatalf("loop detail = %q, want the gate named with the round limit", res.LoopDetail)
	}
	if strings.Contains(res.LoopDetail, "findings open") {
		t.Fatalf("loop detail = %q, want no findings listed: the re-review was clean", res.LoopDetail)
	}
	rec := reported.last(t)
	if rec.Ready || rec.FindingsOnly || !rec.NeedsOwner {
		t.Fatalf("ready = %v, findings only = %v, needs owner = %v, want the owner's (detail %q)",
			rec.Ready, rec.FindingsOnly, rec.NeedsOwner, rec.LoopDetail)
	}
}

// repairRun drives a one-finding run whose fix round leaves gate failing on the
// first check after it and passes every later one, with the clock at elapsed
// after the run's start when the fix round's checks run.
func repairRun(t *testing.T, gate string, elapsed time.Duration) (rec Summary, agent *fakeAgent, review *fakeAgent, logs string) {
	t.Helper()
	const finding = "the retry never bounds its attempts"
	agent = &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{"input":5}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	var out strings.Builder
	deps.Logger = slog.New(slog.NewTextHandler(&out, nil))
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	review = &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}
	deps.ReviewAgent = review
	checkCalls := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checkCalls++
		if checkCalls == 2 {
			clock = started.Add(elapsed)
			return gate, "output for " + gate, nil
		}
		return "", "", nil
	}
	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	return reported.last(t), agent, review, out.String()
}

// TestPrePRLoopRepairsACompileFailureLeftByAFixRound covers the gates that
// compile the tree: a fix round that leaves one failing gets a round on that
// gate's own output before the guards are probed again and the diff re-reviewed,
// and its step carries the gate so its time and tokens reach the run record.
func TestPrePRLoopRepairsACompileFailureLeftByAFixRound(t *testing.T) {
	for _, gate := range []string{checkVet, checkWebBuild} {
		t.Run(gate, func(t *testing.T) {
			rec, agent, review, logs := repairRun(t, gate, time.Minute)

			if agent.calls != 3 {
				t.Fatalf("build agent ran %d times, want the build round, the fix round and one repair round", agent.calls)
			}
			if agent.sessions[2] != "ses_1" {
				t.Fatalf("repair round session = %q, want the build agent's own session continued", agent.sessions[2])
			}
			if agent.rules[2] != agent.rules[0] {
				t.Fatalf("repair round rules = %q, want the build round's %q", agent.rules[2], agent.rules[0])
			}
			if !strings.Contains(agent.prompts[2], gate) || !strings.Contains(agent.prompts[2], "output for "+gate) {
				t.Fatalf("repair round prompt = %q, want it to carry %s and its output", agent.prompts[2], gate)
			}
			if review.calls != 2 {
				t.Fatalf("review agent ran %d times, want the pass and the re-review after the repair", review.calls)
			}
			if !rec.Ready || rec.LoopDetail != "" {
				t.Fatalf("ready = %v, detail = %q, want the repair to leave the run ready", rec.Ready, rec.LoopDetail)
			}
			if len(rec.Steps) != 5 || rec.Steps[3].Phase != PhaseBuild || rec.Steps[3].Round != 3 ||
				rec.Steps[3].Detail != gate || rec.Steps[4].Phase != PhaseReview || rec.Steps[4].Round != 3 {
				t.Fatalf("steps = %+v, want the repair round for %s and its re-review as rounds of their own", rec.Steps, gate)
			}
			if rec.Steps[3].Tokens.Input != 5 {
				t.Fatalf("repair round tokens = %+v, want the round's own", rec.Steps[3].Tokens)
			}
			if !strings.Contains(logs, "msg=repairRoundRan") || !strings.Contains(logs, "gate="+gate) {
				t.Fatalf("logs = %q, want the repair round logged with %s", logs, gate)
			}
		})
	}
}

// TestPrePRLoopRepairsAFormatGateTheFormatterCouldNotFix covers both format
// gates: one its in-place pass could not clear is a file the formatter cannot
// parse, so the build session gets it like any other compile failure.
func TestPrePRLoopRepairsAFormatGateTheFormatterCouldNotFix(t *testing.T) {
	for _, gate := range []string{checkGofmt, checkWebFmtCheck} {
		t.Run(gate, func(t *testing.T) {
			agent := &fakeAgent{
				edit:   edit("version.go", "package x\n"),
				events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
			}
			deps, _, reported := testDeps(validObjects(), agent)
			deps.ReviewAgent = &fakeAgent{eventsFn: func(call int) string {
				if call == 1 {
					return reviewEvent("the retry never bounds its attempts")
				}
				return reviewEvent("")
			}}
			var formatted []string
			deps.Format = formatterWriting(&formatted, "version.go")
			deps.Checks = func(context.Context, string, []string) (string, string, error) {
				if agent.calls == 2 {
					return gate, "version.go is not formatted", nil
				}
				return "", "", nil
			}

			if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(formatted, []string{gate}) {
				t.Fatalf("formatter ran for %q, want %s once, then the gate handed to the build session", formatted, gate)
			}
			if agent.calls != 3 {
				t.Fatalf("build agent ran %d times, want the fix round and one repair round for %s", agent.calls, gate)
			}
			rec := reported.last(t)
			if !rec.Ready || rec.Steps[3].Detail != gate {
				t.Fatalf("ready = %v with steps %+v, want a repair round for %s leaving the run ready", rec.Ready, rec.Steps, gate)
			}
		})
	}
}

// spendingAgent runs a fakeAgent and, on call, moves clock on to the deadline
// the runner gave that call plus overrun — so a round that uses its whole
// timeout costs the timeline what it would in production, and a round that
// overruns its own deadline can be scripted too.
type spendingAgent struct {
	agent   *fakeAgent
	clock   *time.Time
	call    int
	overrun time.Duration
}

func (a spendingAgent) Run(ctx context.Context, dir, session, prompt, rules string, stdout, stderr io.Writer) error {
	if a.agent.calls+1 == a.call {
		if deadline, ok := ctx.Deadline(); ok {
			*a.clock = (*a.clock).Add(time.Until(deadline) + a.overrun)
		}
	}
	return a.agent.Run(ctx, dir, session, prompt, rules, stdout, stderr)
}

// repairDeadlineRun drives a one-finding run whose fix round's checks leave gate
// failing, with the clock at elapsed after the run's start when they run and
// every later check reporting gate again. The build agent spends each deadline
// it is given plus overrun, so a repair round that uses — or overruns — its own
// timeout is the test's own doing rather than the fake standing still.
func repairDeadlineRun(t *testing.T, gate string, elapsed, overrun time.Duration) (rec Summary, agent *fakeAgent, checks int) {
	t.Helper()
	agent = &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	deps.Agent = spendingAgent{agent: agent, clock: &clock, call: 3, overrun: overrun}
	deps.ReviewAgent = &fakeAgent{events: reviewEvent("the retry never bounds its attempts")}
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		if checks == 2 {
			clock = started.Add(elapsed)
		}
		if checks >= 2 {
			return gate, "output for " + gate, nil
		}
		return "", "", nil
	}
	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	return reported.last(t), agent, checks
}

// TestPrePRLoopLeavesTheRepairRoundsChecksTheirRoom covers a repair round that
// spends its whole deadline at the floor: the round stops repairCheckRoom short
// of the budget, so the checks after it still run and the gate they report
// reaches the PR's notes instead of the run recording a spent cap.
func TestPrePRLoopLeavesTheRepairRoundsChecksTheirRoom(t *testing.T) {
	rec, agent, checks := repairDeadlineRun(t, checkVet, nfr1RunCap-commitStepsFloor-repairRoundFloor, 0)

	if agent.calls != 3 {
		t.Fatalf("build agent ran %d times, want the fix round and its repair round", agent.calls)
	}
	if checks != 3 {
		t.Fatalf("checks ran %d times, want the fix round's, the repair's and the one after it", checks)
	}
	if !strings.Contains(rec.LoopDetail, "checks: "+checkVet+" failing after 1 fix round (review time spent)") {
		t.Fatalf("loop detail = %q, want the gate the checks after the repair reported", rec.LoopDetail)
	}
	if strings.Contains(rec.LoopDetail, "commit steps keep") {
		t.Fatalf("loop detail = %q, want no cap stop: the round left its checks repairCheckRoom", rec.LoopDetail)
	}
}

// TestPrePRLoopMarksTheGateForTheOwnerWhenTheRepairRoundsChecksSpendTheCap
// covers the other side: the checks after the repair find repairBudget already
// spent, so the run is out of time with the gate the fix round left failing,
// and opens ready for the owner with its work kept rather than as a draft
// naming the stop.
func TestPrePRLoopMarksTheGateForTheOwnerWhenTheRepairRoundsChecksSpendTheCap(t *testing.T) {
	rec, agent, _ := repairDeadlineRun(t, checkVet, nfr1RunCap-commitStepsFloor-repairRoundFloor,
		repairCheckRoom+time.Minute)

	if agent.calls != 3 {
		t.Fatalf("build agent ran %d times, want the fix round and its repair round", agent.calls)
	}
	if rec.Outcome != OutcomeBuilt || rec.Phase != PhaseCommit || rec.Ready || !rec.NeedsOwner || rec.StopReason != "" ||
		!strings.Contains(rec.LoopDetail, "fix round 1's edits not checked or re-reviewed (run time spent)") ||
		!strings.Contains(rec.LoopDetail, "checks: vet failing after 1 fix round (run time spent)") {
		t.Fatalf("record = %s at %s, ready = %v, needs owner = %v, stop = %q, detail = %q, want the owner's naming the gate out of time",
			rec.Outcome, rec.Phase, rec.Ready, rec.NeedsOwner, rec.StopReason, rec.LoopDetail)
	}
}

// TestPrePRLoopDraftsWhenTheRepairRoundFails covers the repair round's own
// failure: it is classified like any other build call's, nothing re-reviews the
// diff, and the run opens as a draft naming it.
func TestPrePRLoopDraftsWhenTheRepairRoundFails(t *testing.T) {
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
		errFn: func(call int) error {
			if call == 3 {
				return errors.New("exit status 1")
			}
			return nil
		},
	}
	deps, _, reported := testDeps(validObjects(), agent)
	review := &fakeAgent{events: reviewEvent("the retry never bounds its attempts")}
	deps.ReviewAgent = review
	checkCalls := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checkCalls++
		if checkCalls == 2 {
			return checkVet, "vet failed: bad format", nil
		}
		return "", "", nil
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 3 {
		t.Fatalf("build agent ran %d times, want the repair round's own failed attempt", agent.calls)
	}
	if review.calls != 1 {
		t.Fatalf("review agent ran %d times, want the pass alone: the repair failed before a re-review", review.calls)
	}
	if checkCalls != 2 {
		t.Fatalf("checks ran %d times, want the fix round's alone: the repair never finished", checkCalls)
	}
	rec := reported.last(t)
	if rec.Ready || !strings.Contains(rec.LoopDetail, "review:") || !strings.Contains(rec.LoopDetail, "exit status 1") {
		t.Fatalf("ready = %v, detail = %q, want a draft naming the repair round's failure", rec.Ready, rec.LoopDetail)
	}
	if rec.Outcome != OutcomeBuilt || rec.Phase != PhaseCommit {
		t.Fatalf("record = %s at %s, want built at commit with the fix round's edits kept", rec.Outcome, rec.Phase)
	}
}

// TestPrePRLoopRepairsOnceAcrossTwoFixRounds covers the ceiling over the loop: a
// second fix round that leaves vet failing starts no second repair round.
func TestPrePRLoopRepairsOnceAcrossTwoFixRounds(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	var out strings.Builder
	deps.Logger = slog.New(slog.NewTextHandler(&out, nil))
	deps.ReviewAgent = &fakeAgent{eventsFn: func(call int) string {
		if call < 3 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		if agent.calls >= 2 {
			return checkVet, "vet failed: bad format", nil
		}
		return "", "", nil
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 4 {
		t.Fatalf("build agent ran %d times, want the build, two fix rounds and one repair round", agent.calls)
	}
	if got := strings.Count(out.String(), "msg=repairRoundRan"); got != 1 {
		t.Fatalf("repair rounds logged = %d, want the one across both fix rounds", got)
	}
	rec := reported.last(t)
	if rec.Ready || !rec.NeedsOwner || !strings.Contains(rec.LoopDetail, "checks: vet failing after 2 fix rounds (round limit reached)") {
		t.Fatalf("ready = %v, needs owner = %v, detail = %q, want the owner's naming the gate and the round limit",
			rec.Ready, rec.NeedsOwner, rec.LoopDetail)
	}
}

// TestPrePRLoopTakesAtMostOneRepairRound covers the repair round's ceiling: a
// gate still failing after it goes to the second fix round, and still failing
// after that starts no second repair round and is recorded in the notes.
func TestPrePRLoopTakesAtMostOneRepairRound(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		if agent.calls >= 2 {
			return checkVet, "vet failed: duplicate function newThing", nil
		}
		return "", "", nil
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 4 {
		t.Fatalf("build agent ran %d times, want the fix round, one repair round and the second fix round only", agent.calls)
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatal("ready = true, want false: vet still fails")
	}
	if !strings.Contains(rec.LoopDetail, "checks: vet failing after 2 fix rounds (round limit reached)") {
		t.Fatalf("loop detail = %q, want the gate still failing named", rec.LoopDetail)
	}
}

// TestPrePRLoopFeedsATestOrLintFailureLeftByAFixRoundToTheSecondRound covers
// the gates the repair round does not answer: one that is not compile-level
// gets no repair round, and with no finding left the second fix round gets the
// gate's name and output; once that round's checks pass and its re-check is
// clean, the run is ready with no checks detail and nothing for the owner.
func TestPrePRLoopFeedsATestOrLintFailureLeftByAFixRoundToTheSecondRound(t *testing.T) {
	for _, gate := range []string{checkTest, checkLint, checkWebLint} {
		t.Run(gate, func(t *testing.T) {
			rec, agent, review, logs := repairRun(t, gate, time.Minute)

			if agent.calls != 3 {
				t.Fatalf("build agent ran %d times, want the build round and two fix rounds", agent.calls)
			}
			if !strings.Contains(agent.prompts[2], "`"+gate+"`") || !strings.Contains(agent.prompts[2], "output for "+gate) {
				t.Fatalf("second fix round prompt = %q, want %s and its output", agent.prompts[2], gate)
			}
			if review.calls != 3 {
				t.Fatalf("review agent ran %d times, want the pass and a re-review after each round", review.calls)
			}
			if strings.Contains(logs, "msg=repairRoundRan") {
				t.Fatalf("logs = %q, want no repair round for %s", logs, gate)
			}
			if !rec.Ready || rec.NeedsOwner || rec.FindingsOnly || rec.LoopDetail != "" {
				t.Fatalf("ready = %v, needs owner = %v, findings only = %v, detail = %q, want ready with no checks detail",
					rec.Ready, rec.NeedsOwner, rec.FindingsOnly, rec.LoopDetail)
			}
		})
	}
}

// TestPrePRLoopRepairsOnlyWithSixMinutesOfRunCapLeft covers the repair round's
// budget gate: it needs repairRoundFloor of the run cap beyond the commit
// reserve, and exactly that much still starts it and its checks.
func TestPrePRLoopRepairsOnlyWithSixMinutesOfRunCapLeft(t *testing.T) {
	tests := []struct {
		name    string
		elapsed time.Duration
		repairs bool
	}{
		{"exactly the floor", nfr1RunCap - commitStepsFloor - repairRoundFloor, true},
		{"one minute under it", nfr1RunCap - commitStepsFloor - repairRoundFloor + time.Minute, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec, agent, _, logs := repairRun(t, checkVet, tt.elapsed)

			want := 2
			if tt.repairs {
				want = 3
			}
			if agent.calls != want {
				t.Fatalf("build agent ran %d times, want %d with %s of the run cap beyond the reserve left",
					agent.calls, want, (nfr1RunCap - commitStepsFloor - tt.elapsed).String())
			}
			if got := strings.Contains(logs, "msg=repairRoundRan"); got != tt.repairs {
				t.Fatalf("repair round ran = %v, want %v (logs %q)", got, tt.repairs, logs)
			}
			if rec.Ready {
				t.Fatalf("ready = true (detail %q), want false: no review call re-checks the fix round", rec.LoopDetail)
			}
			if tt.repairs && strings.Contains(rec.LoopDetail, "checks: ") {
				t.Fatalf("loop detail = %q, want no failing gate once the repair round fixed it", rec.LoopDetail)
			}
			if !tt.repairs && !strings.Contains(rec.LoopDetail, "checks: vet failing after 1 fix round (review time spent)") {
				t.Fatalf("loop detail = %q, want the gate carried in the notes when no round fits", rec.LoopDetail)
			}
		})
	}
}

// TestPrePRLoopLabelsFindingsNotReReviewedWhenTheBudgetIsSpent is FR-59's
// second acceptance criterion: when the run-duration budget leaves no room for
// the re-review, the detail must not claim the findings are open — it labels
// them addressed by the fix round but not re-reviewed.
func TestPrePRLoopLabelsFindingsNotReReviewedWhenTheBudgetIsSpent(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	review := &fakeAgent{events: reviewEvent(finding)}
	deps.ReviewAgent = review
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	checkCalls := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checkCalls++
		if checkCalls == 2 {
			clock = runCapReachedAt(started)
		}
		return "", "", nil
	}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if review.calls != 1 {
		t.Fatalf("review agent ran %d times, want 1: the budget was spent before the re-review", review.calls)
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatal("ready = true, want false: a finding was never re-reviewed")
	}
	if !strings.Contains(rec.LoopDetail, "addressed by a fix round, not re-reviewed") {
		t.Fatalf("loop detail = %q, want the addressed-not-re-reviewed label", rec.LoopDetail)
	}
	if !strings.Contains(rec.LoopDetail, finding) {
		t.Fatalf("loop detail = %q, want it to carry the finding", rec.LoopDetail)
	}
	if strings.Contains(rec.LoopDetail, "review findings open") {
		t.Fatalf("loop detail = %q, must not call the findings open when they were not re-reviewed", rec.LoopDetail)
	}
	if !strings.Contains(rec.LoopDetail, "the review stage's") ||
		!strings.Contains(rec.LoopDetail, "budget was spent") {
		t.Fatalf("loop detail = %q, want it to name the budget that ran out", rec.LoopDetail)
	}
	if rec.ReviewFindingsOpen != 1 {
		t.Fatalf("open findings = %d, want the finding that was never re-checked counted", rec.ReviewFindingsOpen)
	}
}

// TestPrePRLoopDrivesAFixRoundFromAGuardNoTestCovers is the mechanical half of
// the pre-open review: the scan breaks the guard the diff adds, the finding
// reaches the build session's fix round, and the run records it as still open
// once the fixed diff is probed again.
func TestPrePRLoopDrivesAFixRoundFromAGuardNoTestCovers(t *testing.T) {
	const finding = "guard at a.go:4 can be removed and every test in . still passes"
	agent := &fakeAgent{
		edit:   edit("a.go", guardedFile),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	probes := 0
	deps.PackageTests = func(context.Context, string, string) (bool, string, error) {
		probes++
		return false, "", nil // every test passes: the guard is uncovered
	}
	review := &fakeAgent{events: reviewEvent("")}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if probes != 3 {
		t.Fatalf("probed the guard %d times, want once before each fix round and once after it", probes)
	}
	if agent.calls != 3 {
		t.Fatalf("build agent ran %d times, want 3: the guard's finding gets both fix rounds", agent.calls)
	}
	if !strings.Contains(agent.prompts[1], finding) || !strings.Contains(agent.prompts[2], finding) {
		t.Fatalf("fix round prompts = %q, want each to carry the guard's finding", agent.prompts[1:])
	}
	if !strings.Contains(review.prompts[0], "early return") {
		t.Fatalf("review prompt = %q, want the checks a walkthrough makes", review.prompts[0])
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatal("ready = true, want false: the guard is still uncovered")
	}
	if !strings.Contains(rec.LoopDetail, finding) {
		t.Fatalf("loop detail = %q, want it to name the guard still open", rec.LoopDetail)
	}
	if len(rec.Steps) != 6 || rec.Steps[2].Detail != finding || rec.Steps[4].Detail != finding ||
		rec.Steps[4].Phase != PhaseBuild || rec.Steps[4].Round != 3 {
		t.Fatalf("steps = %+v, want the build, the review, and each fix round carrying the guard's finding", rec.Steps)
	}
	if want := []ReviewFinding{{Finding: finding, Resolution: "still open after round 3", Grade: GradeMed}}; !slices.Equal(rec.ReviewFindings, want) {
		t.Fatalf("findings = %+v, want %+v", rec.ReviewFindings, want)
	}
}

// TestPrePRLoopRecordsAGuardTheFixRoundCovered is the other resolution: once a
// test catches the broken guard, the run leaves it fixed and opens ready.
func TestPrePRLoopRecordsAGuardTheFixRoundCovered(t *testing.T) {
	const finding = "guard at a.go:4 can be removed and every test in . still passes"
	agent := &fakeAgent{
		edit:   edit("a.go", guardedFile),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	probes := 0
	deps.PackageTests = func(context.Context, string, string) (bool, string, error) {
		probes++
		return probes > 1, "", nil // a test catches the break once the fix round has been in
	}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	rec := reported.last(t)
	if !rec.Ready || rec.LoopDetail != "" {
		t.Fatalf("record ready = %v, detail = %q, want ready with no detail", rec.Ready, rec.LoopDetail)
	}
	if want := []ReviewFinding{{Finding: finding, Resolution: "fixed in round 2", Grade: GradeMed}}; !slices.Equal(rec.ReviewFindings, want) {
		t.Fatalf("findings = %+v, want %+v", rec.ReviewFindings, want)
	}
}

// TestPrePRLoopReportsTheGuardsTheBuildBudgetLeftUnprobed is AC3 at the run
// level: probes that spend the build stage's budget leave the guards after them
// unprobed, the summary the PR body is rendered from records how many, and the
// run still opens ready — a guard no probe reached is not a finding.
func TestPrePRLoopReportsTheGuardsTheBuildBudgetLeftUnprobed(t *testing.T) {
	const guards = 3
	var src strings.Builder
	src.WriteString("package x\n")
	for i := range guards {
		fmt.Fprintf(&src, "\nfunc f%d(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n", i)
	}
	agent := &fakeAgent{edit: edit("a.go", src.String())}
	deps, _, reported := testDeps(validObjects(), agent)
	now := time.Now()
	// Each probe spends half the build stage's budget, so the scan reaches two
	// of the three guards and the third finds it spent.
	deps.PackageTests = func(context.Context, string, string) (bool, string, error) {
		now = now.Add(nfr1BuildBudget / 2)
		return true, "", nil // a test catches every break
	}
	deps.Now = func() time.Time { return now }
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	rec := reported.last(t)
	if rec.GuardsUntested != 1 {
		t.Fatalf("guards untested = %d, want the 1 the build stage's budget left", rec.GuardsUntested)
	}
	if !rec.Ready || rec.LoopDetail != "" {
		t.Fatalf("record ready = %v, detail = %q, want ready with no detail: a guard no probe reached is not a finding", rec.Ready, rec.LoopDetail)
	}
}

// guardsSource is a file adding n guards with distinct headers, so each has a
// key of its own: f0 guards e0, f1 guards e1, and so on.
func guardsSource(n int) string {
	var src strings.Builder
	src.WriteString("package x\n")
	for i := range n {
		fmt.Fprintf(&src, "\nfunc f%d(e%d error) error {\n\tif e%d != nil {\n\t\treturn e%d\n\t}\n\treturn nil\n}\n", i, i, i, i)
	}
	return src.String()
}

// probedGuard is the header of the guard a probe broke in dir's a.go, read
// from the `false && (` the break wraps the condition in.
func probedGuard(t *testing.T, dir string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, "a.go"))
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(body), "false && (")
	if !ok {
		t.Fatal("probe ran with no guard broken")
	}
	cond, _, _ := strings.Cut(rest, ")")
	return cond
}

// TestPrePRLoopReScanSkipsAGuardTheBuildScanProvedCovered keeps the post-fix
// scan off the review's budget: it re-probes the guard that was a finding, and
// not the one the build stage's scan already proved a test covers.
func TestPrePRLoopReScanSkipsAGuardTheBuildScanProvedCovered(t *testing.T) {
	agent := &fakeAgent{
		edit:   edit("a.go", guardsSource(2)),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	var probed []string
	deps.PackageTests = func(_ context.Context, dir, _ string) (bool, string, error) {
		cond := probedGuard(t, dir)
		probed = append(probed, cond)
		return cond == "e1 != nil", "", nil // only e1's break fails a test
	}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if want := []string{"e0 != nil", "e1 != nil", "e0 != nil", "e0 != nil"}; !slices.Equal(probed, want) {
		t.Fatalf("probed %v, want %v: both guards once, then only the finding after each fix round", probed, want)
	}
	if rec := reported.last(t); rec.Ready || !rec.FindingsOnly || rec.GuardsUntested != 0 {
		t.Fatalf("ready = %v, findings only = %v, guards untested = %d, want the one uncovered guard open and every guard probed",
			rec.Ready, rec.FindingsOnly, rec.GuardsUntested)
	}
	if strings.Contains(logs.String(), "msg=guardsUntested") {
		t.Fatalf("logs = %q, want no guardsUntested line for a run that probed every guard", logs.String())
	}
}

// TestPrePRLoopCapsEachPostFixScanAtTheReviewStagesCap keeps a post-fix scan
// inside the review stage's floor: the build scan probes its cap of guards, and
// each fix round's scan re-probes every finding but tries no more than
// maxMutantsPerReviewScan guards no scan tried before.
func TestPrePRLoopCapsEachPostFixScanAtTheReviewStagesCap(t *testing.T) {
	const guards = maxMutantsPerScan + maxFixRounds*maxMutantsPerReviewScan + 1
	agent := &fakeAgent{
		edit:   edit("a.go", guardsSource(guards)),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, _ := testDeps(validObjects(), agent)
	probes := 0
	deps.PackageTests = func(_ context.Context, dir, _ string) (bool, string, error) {
		probes++
		var n int
		if _, err := fmt.Sscanf(probedGuard(t, dir), "e%d", &n); err != nil {
			t.Fatal(err)
		}
		return n >= maxMutantsPerScan, "", nil // the build scan's guards stay findings
	}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if want := (1+maxFixRounds)*maxMutantsPerScan + maxFixRounds*maxMutantsPerReviewScan; probes != want {
		t.Fatalf("probed %d times, want %d: the build scan's cap, then every finding and the review cap after each fix round", probes, want)
	}
}

// TestPrePRLoopProbesTheGuardsTheBuildBudgetLeftOnceTheReviewScansReachThem is
// AC3 over a run that re-scans: the count the build stage's budget left is
// logged once, a guard it left gets its verdict from the first fix round's scan,
// and the summary then counts what no scan has reached a verdict for.
func TestPrePRLoopProbesTheGuardsTheBuildBudgetLeftOnceTheReviewScansReachThem(t *testing.T) {
	agent := &fakeAgent{
		edit:   edit("a.go", guardsSource(3)),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	now := time.Now()
	probes := 0
	// The build scan's two probes spend its budget, so e2 is left untested;
	// e0 stays a finding, so two fix rounds each re-scan.
	deps.PackageTests = func(_ context.Context, dir, _ string) (bool, string, error) {
		probes++
		if probes <= 2 {
			now = now.Add(nfr1BuildBudget / 2)
		}
		return probedGuard(t, dir) != "e0 != nil", "", nil
	}
	deps.Now = func() time.Time { return now }
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if probes != 5 {
		t.Fatalf("probed %d times, want 5: e0 and e1, then e0 and e2 after the first fix round, then e0 alone", probes)
	}
	if rec := reported.last(t); rec.GuardsUntested != 0 {
		t.Fatalf("guards untested = %d, want 0: the last scan reached a verdict for every guard", rec.GuardsUntested)
	}
	if got := strings.Count(logs.String(), "msg=guardsUntested"); got != 1 {
		t.Fatalf("logged guardsUntested %d times, want once", got)
	}
	if !strings.Contains(logs.String(), "msg=guardsUntested count=1") {
		t.Fatalf("logs = %q, want the build scan's count", logs.String())
	}
}

// TestPrePRLoopCountsAGuardWhoseProbeCouldNotRunAsUntested covers the other way
// a guard is left without a verdict: the probe fails to run, so the summary
// counts it and no finding is made.
func TestPrePRLoopCountsAGuardWhoseProbeCouldNotRunAsUntested(t *testing.T) {
	agent := &fakeAgent{edit: edit("a.go", guardedFile)}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.PackageTests = func(context.Context, string, string) (bool, string, error) {
		return false, "", errors.New("no docker")
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	rec := reported.last(t)
	if rec.GuardsUntested != 1 || len(rec.ReviewFindings) != 0 {
		t.Fatalf("guards untested = %d, findings = %+v, want the guard counted and no finding", rec.GuardsUntested, rec.ReviewFindings)
	}
}

// TestPrePRLoopKeepsAGuardFindingOpenWhenNoScanReprobedIt jumps the clock to
// the reserve before the post-fix scan, so the guard is never re-broken: a
// guard no probe has shown covered stays open.
func TestPrePRLoopKeepsAGuardFindingOpenWhenNoScanReprobedIt(t *testing.T) {
	agent := &fakeAgent{edit: edit("a.go", guardedFile)}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		if checks == 2 {
			clock = runCapSpentAt(started)
		}
		return "", "", nil
	}
	deps.PackageTests = func(context.Context, string, string) (bool, string, error) {
		return false, "", nil // every test passes: nothing covers the guard
	}
	review := &fakeAgent{events: reviewEvent("")}
	deps.ReviewAgent = review

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatalf("ready = true (detail %q), want false: no probe showed the guard covered", rec.LoopDetail)
	}
	if len(rec.ReviewFindings) != 1 || rec.ReviewFindings[0].Resolution != stillOpenText || rec.ReviewFindingsOpen != 1 {
		t.Fatalf("findings = %+v, open = %d, want the guard still open", rec.ReviewFindings, rec.ReviewFindingsOpen)
	}
}

// TestPrePRLoopGradesAGuardFindingMed: a guard the mutant scan finds no test
// covering is graded med on its row and in the open counts.
func TestPrePRLoopGradesAGuardFindingMed(t *testing.T) {
	agent := &fakeAgent{edit: edit("a.go", guardedFile)}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		if checks == 2 {
			clock = runCapSpentAt(started)
		}
		return "", "", nil
	}
	deps.PackageTests = func(context.Context, string, string) (bool, string, error) {
		return false, "", nil
	}
	deps.ReviewAgent = &fakeAgent{events: reviewEvent("")}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	rec := reported.last(t)
	if len(rec.ReviewFindings) != 1 || rec.ReviewFindings[0].Grade != GradeMed || rec.ReviewFindingsOpenByGrade != (GradeCounts{Med: 1}) {
		t.Fatalf("findings = %+v, by grade %+v, want the guard open and graded med", rec.ReviewFindings, rec.ReviewFindingsOpenByGrade)
	}
}

// TestPrePRLoopSecondFixRoundResolvesAFindingTheFirstLeftOpen is the second
// round doing its job: a re-check that still reports the finding starts one more
// fix round on the build session, and a clean second re-check leaves the run
// ready with the finding recorded as fixed in that round.
func TestPrePRLoopSecondFixRoundResolvesAFindingTheFirstLeftOpen(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	agent.eventsFn = func(call int) string {
		if call == 3 {
			return `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{"input":40,"output":10}}}` + "\n"
		}
		return `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{"input":1}}}` + "\n"
	}
	deps, _, reported := testDeps(validObjects(), agent)
	review := &fakeAgent{eventsFn: func(call int) string {
		if call < 3 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if review.calls != 3 {
		t.Fatalf("review agent ran %d times, want the pass and a re-review after each fix round", review.calls)
	}
	if agent.calls != 3 {
		t.Fatalf("build agent ran %d times, want the build round and two fix rounds", agent.calls)
	}
	if agent.sessions[2] != "ses_1" {
		t.Fatalf("second fix round session = %q, want the build agent's own session continued", agent.sessions[2])
	}
	if !strings.Contains(agent.prompts[2], finding) {
		t.Fatalf("second fix round prompt = %q, want it to carry the finding the re-check reported", agent.prompts[2])
	}
	rec := reported.last(t)
	if !rec.Ready || rec.LoopDetail != "" {
		t.Fatalf("record ready = %v, detail = %q, want ready with no detail", rec.Ready, rec.LoopDetail)
	}
	if want := []ReviewFinding{{Finding: finding, Resolution: "fixed in round 3", Source: "p/r"}}; !slices.Equal(rec.ReviewFindings, want) {
		t.Fatalf("findings = %+v, want %+v", rec.ReviewFindings, want)
	}
	if len(rec.Steps) != 6 || rec.Steps[4].Phase != PhaseBuild || rec.Steps[4].Round != 3 || rec.Steps[4].Detail != finding ||
		rec.Steps[5].Phase != PhaseReview || rec.Steps[5].Round != 3 {
		t.Fatalf("steps = %+v, want the second fix round and its re-review as rounds of their own", rec.Steps)
	}
	// The second round is priced on its own step, and the summary carries that
	// cost for the PR notes to report.
	if rec.Steps[4].Tokens.Input != 40 || rec.Steps[4].Tokens.Output != 10 {
		t.Fatalf("second fix round tokens = %+v, want the round's own", rec.Steps[4].Tokens)
	}
	if rec.ReviewSecondRound == nil || rec.ReviewSecondRound.Round != 3 ||
		rec.ReviewSecondRound.Tokens.Input != 40 || rec.ReviewSecondRound.Tokens.Output != 10 {
		t.Fatalf("second round cost = %+v, want round 3's own tokens", rec.ReviewSecondRound)
	}
}

// TestPrePRLoopTakesNoSecondFixRoundWithoutBudget is the other side of the
// ceiling: a review stage with no budget left for the one extra round takes
// none, and the run stops as it did when a review had a single fix round.
func TestPrePRLoopTakesNoSecondFixRoundWithoutBudget(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	review := &fakeAgent{events: reviewEvent(finding)}
	review.edit = func(string) error {
		if review.calls == 2 {
			// The pass and the re-review spend the whole review budget, so no
			// second fix round may start.
			clock = runCapSpentAt(started)
		}
		return nil
	}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 {
		t.Fatalf("build agent ran %d times, want the build round and one fix round: no budget was left for a second", agent.calls)
	}
	if review.calls != 2 {
		t.Fatalf("review agent ran %d times, want the pass and the re-review", review.calls)
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatal("ready = true, want false: the finding is still open")
	}
	if !strings.Contains(rec.LoopDetail, finding) {
		t.Fatalf("loop detail = %q, want it to name the finding still open", rec.LoopDetail)
	}
	if !strings.Contains(rec.LoopDetail, "fix round skipped") ||
		!strings.Contains(rec.LoopDetail, "the review stage's") {
		t.Fatalf("loop detail = %q, want the refused round to name the spent budget", rec.LoopDetail)
	}
	// One round ran, so the rows read as they did before there was a second one.
	if want := []ReviewFinding{{Finding: finding, Resolution: "still open", Source: "p/r"}}; !slices.Equal(rec.ReviewFindings, want) {
		t.Fatalf("findings = %+v, want %+v", rec.ReviewFindings, want)
	}
	if rec.ReviewSecondRound != nil {
		t.Fatalf("second round cost = %+v, want none: no second round ran", rec.ReviewSecondRound)
	}
}

// reviewSpentAtFixRun drives a one-finding run whose review stage ends as the
// fix round's checks finish, with the clock at runCapSpentAt: the point the
// commit reserve begins. reviews is the review agent, whose first call makes
// the finding; every check from the fix round's on reports gate failing when it
// is not empty, so a repair round finds it failing too. reviewsAtFix is how
// many review calls had run when the fix round's checks did.
func reviewSpentAtFixRun(t *testing.T, reviews *fakeAgent, gate string) (rec Summary, reviewsAtFix int) {
	t.Helper()
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	checkCalls := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checkCalls++
		if checkCalls == 2 {
			clock = runCapSpentAt(started)
			reviewsAtFix = reviews.calls
		}
		if checkCalls >= 2 {
			return gate, "output", nil
		}
		return "", "", nil
	}
	deps.ReviewAgent = reviews
	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	return reported.last(t), reviewsAtFix
}

// TestPrePRLoopKeepsAGuardTheScanStillFindsUncoveredOpenWithNoReReview covers
// the post-fix scan re-breaking a guard as the review stage's time runs out: a
// clean review pass does not close a guard no test covers, though no re-review
// follows the scan.
func TestPrePRLoopKeepsAGuardTheScanStillFindsUncoveredOpenWithNoReReview(t *testing.T) {
	agent := &fakeAgent{edit: edit("a.go", guardedFile)}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	probes := 0
	deps.PackageTests = func(context.Context, string, string) (bool, string, error) {
		probes++
		if probes == 2 {
			// The post-fix scan's probe is the last thing the review stage has
			// time for.
			clock = runCapSpentAt(started)
		}
		return false, "", nil // every test passes: nothing covers the guard
	}
	review := &fakeAgent{events: reviewEvent("")}
	deps.ReviewAgent = review

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	rec := reported.last(t)
	if review.calls != 1 {
		t.Fatalf("review ran %d times, want the pass alone", review.calls)
	}
	if rec.Ready {
		t.Fatalf("ready = true (detail %q), want false: the guard is still uncovered", rec.LoopDetail)
	}
	if len(rec.ReviewFindings) != 1 || !strings.Contains(rec.ReviewFindings[0].Finding, "a.go:4") || rec.ReviewFindings[0].Resolution != stillOpenText {
		t.Fatalf("findings = %+v, want the guard at a.go:4 still open", rec.ReviewFindings)
	}
}

// TestPrePRLoopListsAGuardTheFixRoundAddedOpenWithNoReReview covers a guard
// the fix round itself added that the post-fix scan finds uncovered as the
// review stage's time runs out: it is listed open beside the finding the round
// addressed.
func TestPrePRLoopListsAGuardTheFixRoundAddedOpenWithNoReReview(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{}
	agent.edit = func(dir string) error {
		if agent.calls == 2 {
			return edit("a.go", guardedFile)(dir)
		}
		return edit("version.go", "package x\n")(dir)
	}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	deps.PackageTests = func(context.Context, string, string) (bool, string, error) {
		clock = runCapSpentAt(started)
		return false, "", nil // every test passes: nothing covers the guard
	}
	review := &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}
	deps.ReviewAgent = review

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	rec := reported.last(t)
	if review.calls != 1 || agent.calls != 2 {
		t.Fatalf("review ran %d times and the build %d, want the pass alone, the build and one fix round", review.calls, agent.calls)
	}
	if rec.Ready {
		t.Fatalf("ready = true (detail %q), want false", rec.LoopDetail)
	}
	if len(rec.ReviewFindings) != 2 || rec.ReviewFindings[0].Resolution != "addressed in round 2, not re-checked" ||
		!strings.Contains(rec.ReviewFindings[1].Finding, "a.go:4") || rec.ReviewFindings[1].Resolution != stillOpenText {
		t.Fatalf("findings = %+v, want the finding not re-checked and the guard at a.go:4 still open", rec.ReviewFindings)
	}
	if rec.ReviewFindingsOpen != 2 {
		t.Fatalf("open findings = %d, want both counted", rec.ReviewFindingsOpen)
	}
}

// TestPrePRLoopMakesNoReviewCallWhenTheStageEndsWithTheFixRound covers a fix
// round whose checks spend the review stage's budget: no review call runs from
// the commit reserve, and the run reports the finding as addressed but not
// re-reviewed, naming the review stage's budget, and is not ready.
func TestPrePRLoopMakesNoReviewCallWhenTheStageEndsWithTheFixRound(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	review := &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}

	rec, reviewsAtFix := reviewSpentAtFixRun(t, review, "")

	if reviewsAtFix != 1 || review.calls != reviewsAtFix {
		t.Fatalf("review ran %d times before the fix round's checks and %d after, want the pass alone and none after",
			reviewsAtFix, review.calls-reviewsAtFix)
	}
	if rec.Ready || !rec.FindingsOnly || rec.NeedsOwner {
		t.Fatalf("ready = %v, findings only = %v, needs owner = %v (detail %q), want not ready on the finding alone",
			rec.Ready, rec.FindingsOnly, rec.NeedsOwner, rec.LoopDetail)
	}
	if !strings.HasPrefix(rec.LoopDetail, "findings addressed by a fix round, not re-reviewed: "+finding+" (the review stage's ") ||
		!strings.Contains(rec.LoopDetail, "-minute budget was spent)") {
		t.Fatalf("loop detail = %q, want the finding named as not re-reviewed on the review stage's budget", rec.LoopDetail)
	}
	if want := []ReviewFinding{{Finding: finding, Resolution: "addressed in round 2, not re-checked", Source: "p/r"}}; !slices.Equal(rec.ReviewFindings, want) {
		t.Fatalf("findings = %+v, want %+v", rec.ReviewFindings, want)
	}
	if rec.ReviewFindingsOpen != 1 {
		t.Fatalf("open findings = %d, want the finding that was not re-checked counted", rec.ReviewFindingsOpen)
	}
}

// TestPrePRLoopOpensNoFindingForAnUnprobedGuardNoRoundIssued covers a guard the
// build scan's budget left and every re-scan then fails to probe: it is counted
// as unprobed, and only the guard that was a finding stays open.
func TestPrePRLoopOpensNoFindingForAnUnprobedGuardNoRoundIssued(t *testing.T) {
	agent := &fakeAgent{
		edit:   edit("a.go", guardsSource(2)),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	now := time.Now()
	probes := 0
	// The first probe spends the build stage's budget, so e1 is left; every
	// probe of e1 after that fails to run while e0 stays uncovered.
	deps.PackageTests = func(_ context.Context, dir, _ string) (bool, string, error) {
		probes++
		if probes == 1 {
			now = now.Add(nfr1BuildBudget)
		}
		if probedGuard(t, dir) == "e1 != nil" {
			return false, "", errors.New("no docker")
		}
		return false, "", nil
	}
	deps.Now = func() time.Time { return now }
	deps.ReviewAgent = &fakeAgent{events: reviewEvent("")}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	rec := reported.last(t)
	if len(rec.ReviewFindings) != 1 || !strings.Contains(rec.ReviewFindings[0].Finding, "a.go:4") || rec.ReviewFindingsOpen != 1 {
		t.Fatalf("findings = %+v, open = %d, want the one guard that was a finding", rec.ReviewFindings, rec.ReviewFindingsOpen)
	}
	if rec.GuardsUntested != 1 {
		t.Fatalf("guards untested = %d, want e1 counted", rec.GuardsUntested)
	}
}

// TestPrePRLoopRecordsTheSecondRoundWhenItsBudgetIsSpent is the extra round's
// other budget path: the round runs, the stage's budget is gone by its checks,
// so no re-check follows — the rows say the finding was addressed without being
// verified, and the round's own cost is still reported.
func TestPrePRLoopRecordsTheSecondRoundWhenItsBudgetIsSpent(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{"input":7}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		if checks == 3 {
			// The second fix round's checks find the run cap spent, so the
			// re-check that would settle its findings never runs.
			clock = runCapReachedAt(started)
		}
		return "", "", nil
	}
	deps.ReviewAgent = &fakeAgent{events: reviewEvent(finding)}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 3 {
		t.Fatalf("build agent ran %d times, want the build round and both fix rounds", agent.calls)
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatal("ready = true, want false: the last round's findings were never re-checked")
	}
	if !strings.Contains(rec.LoopDetail, "addressed by a fix round, not re-reviewed") ||
		!strings.Contains(rec.LoopDetail, "the review stage's") ||
		!strings.Contains(rec.LoopDetail, "budget was spent") {
		t.Fatalf("loop detail = %q, want the addressed-not-re-reviewed label naming the spent budget", rec.LoopDetail)
	}
	if want := []ReviewFinding{{Finding: finding, Resolution: "addressed in round 3, not re-checked", Source: "p/r"}}; !slices.Equal(rec.ReviewFindings, want) {
		t.Fatalf("findings = %+v, want %+v", rec.ReviewFindings, want)
	}
	if rec.ReviewSecondRound == nil || rec.ReviewSecondRound.Round != 3 || rec.ReviewSecondRound.Tokens.Input != 7 {
		t.Fatalf("second round cost = %+v, want round 3's own step", rec.ReviewSecondRound)
	}
}

// TestPrePRLoopLeavesARunWithNoFindingsUntouched is AC6: a guard the tests do
// catch, and a review that found nothing, leave the run exactly as it was —
// no fix round, no findings recorded, no draft.
func TestPrePRLoopLeavesARunWithNoFindingsUntouched(t *testing.T) {
	agent := &fakeAgent{edit: edit("a.go", guardedFile)}
	deps, _, reported := testDeps(validObjects(), agent)
	probes := 0
	deps.PackageTests = func(context.Context, string, string) (bool, string, error) {
		probes++
		return true, "", nil
	}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if probes != 1 {
		t.Fatalf("probed the guard %d times, want once: a run with no finding gets no fix round", probes)
	}
	if agent.calls != 1 {
		t.Fatalf("build agent ran %d times, want 1: no finding, no fix round", agent.calls)
	}
	rec := reported.last(t)
	if !rec.Ready || rec.LoopDetail != "" || len(rec.ReviewFindings) != 0 {
		t.Fatalf("record = ready %v, detail %q, findings %+v; want a run the scan left alone",
			rec.Ready, rec.LoopDetail, rec.ReviewFindings)
	}
	if len(rec.Steps) != 2 || rec.Steps[0].Phase != PhaseBuild || rec.Steps[1].Phase != PhaseReview {
		t.Fatalf("steps = %+v, want the build round then the review pass", rec.Steps)
	}
}

// TestPrePRLoopRecordsFindingsAsOpenWhenNoFixRoundRan holds the budget path
// that skips the fix round whole: nothing was done about the findings, so none
// of them may be reported as addressed by a round that never ran.
func TestPrePRLoopRecordsFindingsAsOpenWhenNoFixRoundRan(t *testing.T) {
	const finding = "guard at a.go:4 can be removed and every test in . still passes"
	agent := &fakeAgent{edit: edit("a.go", guardedFile)}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	deps.PackageTests = func(context.Context, string, string) (bool, string, error) {
		// Every test passes with the guard broken, so the guard is uncovered:
		// the run opens with one finding it never acted on.
		return false, "", nil
	}
	review := &fakeAgent{events: reviewEvent(""), edit: func(string) error {
		// The review pass spends the whole review budget, so nothing is left
		// for the fix round the guard's finding would otherwise get.
		clock = runCapSpentAt(started)
		return nil
	}}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 1 {
		t.Fatalf("build agent ran %d times, want 1: the budget left no fix round", agent.calls)
	}
	if review.calls != 1 {
		t.Fatalf("review agent ran %d times, want the review pass alone", review.calls)
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatal("ready = true, want false: the guard is uncovered and nothing was done about it")
	}
	if !strings.Contains(rec.LoopDetail, "fix round skipped") {
		t.Fatalf("loop detail = %q, want it to say the fix round was skipped", rec.LoopDetail)
	}
	if want := []ReviewFinding{{Finding: finding, Resolution: "still open", Grade: GradeMed}}; !slices.Equal(rec.ReviewFindings, want) {
		t.Fatalf("findings = %+v, want %+v", rec.ReviewFindings, want)
	}
}

func TestReviewAdvancesTheReviewOrderOnAllowanceExhaustion(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	review := &fakeAgent{
		events: reviewEvent(""),
		errFn: func(call int) error {
			if call == 1 {
				return errors.New("exit status 1")
			}
			return nil
		},
		stderrFn: func(call int) string {
			if call == 1 {
				return allowanceStderr
			}
			return ""
		},
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))
	c.ReviewModels = []string{"p/r1", "p/r2"}

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if review.calls != 2 {
		t.Fatalf("review agent ran %d times, want 2: an exhausted allowance moves on to the backup", review.calls)
	}
	models := stepModels(reported.last(t), PhaseReview)
	if !slices.Equal(models, c.ReviewModels) {
		t.Fatalf("review ran on %v, want the ordered list %v", models, c.ReviewModels)
	}
}

// TestReviewSubstitutionIsClampedByTheReviewBudget is the review stage's half
// of the substitution gate: a review model that fails as allowance-exhausted
// steps to its backup on the review's own budget. The build stage has already
// spent its 90 minutes where the review begins, so a substitution clamped by
// the build stage would be refused outright, and one clamped by the build
// stage's remaining time would run the backup past the review's 22 minutes.
func TestReviewSubstitutionIsClampedByTheReviewBudget(t *testing.T) {
	buildAgent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, _ := testDeps(validObjects(), buildAgent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		// The build stage's budget is spent by the time the review begins; the
		// review's own 22 minutes are untouched.
		clock = started.Add(nfr1BuildBudget + time.Minute)
		return "", "", nil
	}
	review := &fakeAgent{
		events: reviewEvent(""),
		errFn: func(call int) error {
			if call == 1 {
				return errors.New("exit status 1")
			}
			return nil
		},
		stderrFn: func(call int) string {
			if call == 1 {
				return allowanceStderr
			}
			return ""
		},
	}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))
	c.ReviewModels = []string{"p/r1", "p/r2"}

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if review.calls != 2 {
		t.Fatalf("review agent ran %d times, want 2: an exhausted allowance steps to the backup on the review's own budget", review.calls)
	}
	if got := time.Until(review.deadlines[1]); got < 22*time.Minute-2*time.Second || got > 22*time.Minute+2*time.Second {
		t.Fatalf("the backup is bounded by %s, want the review's 22 minutes, not what the build stage had left", got)
	}
}

// TestFixRoundSubstitutionIsClampedByTheReviewBudget is the fix round's half of
// the substitution gate: the round resumes the build agent's session under the
// review's budget, so a build model that fails there as allowance-exhausted
// steps to its backup within the review's own 22 minutes even though the build
// stage's 90 have gone.
func TestFixRoundSubstitutionIsClampedByTheReviewBudget(t *testing.T) {
	withFallbacks(t, testFallbackModel)
	const finding = "version.go:1 the change is wrong"
	buildAgent := &fakeAgent{
		edit: edit("version.go", "package x\n"),
		errFn: func(call int) error {
			if call == 2 {
				return errors.New("exit status 1")
			}
			return nil
		},
		stderrFn: func(call int) string {
			if call == 2 {
				return allowanceStderr
			}
			return ""
		},
	}
	deps, _, _ := testDeps(validObjects(), buildAgent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		// The build stage's budget is spent by the time the review begins; the
		// fix round runs on the review's own 22 minutes.
		clock = started.Add(nfr1BuildBudget + time.Minute)
		return "", "", nil
	}
	review := &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))
	c.Model = DefaultModel()

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if buildAgent.calls != 3 {
		t.Fatalf("build agent ran %d times, want 3: the fix round's exhausted allowance steps to its backup on the review's own budget", buildAgent.calls)
	}
	if got := time.Until(buildAgent.deadlines[2]); got < 22*time.Minute-2*time.Second || got > 22*time.Minute+2*time.Second {
		t.Fatalf("the fix round's backup is bounded by %s, want the review's 22 minutes, not what the build stage had left", got)
	}
}

// writerFunc is an io.Writer that hands each write to a function, so a test
// can act on a log line the moment the code under test emits it.
type writerFunc func(p []byte)

func (w writerFunc) Write(p []byte) (int, error) {
	w(p)
	return len(p), nil
}

// TestPrePRLoopDraftsWithoutAReReviewWhenTheScanAfterAFixRoundFails keeps a
// scan that cannot list the fixed diff from reading as one that found nothing:
// the run takes no re-review of guards it could not probe, and the PR says the
// review failed.
func TestPrePRLoopDraftsWithoutAReReviewWhenTheScanAfterAFixRoundFails(t *testing.T) {
	var lock string
	agent := &fakeAgent{}
	agent.edit = func(dir string) error {
		if agent.calls > 1 {
			// A held index lock leaves the changed paths listable, which only
			// reads, but stops the scan marking this round's new file for its
			// line diff.
			lock = strings.TrimSpace(mustGit(t, dir, "rev-parse", "--git-path", "index.lock"))
			if !filepath.IsAbs(lock) {
				lock = filepath.Join(dir, lock)
			}
			if err := os.WriteFile(lock, nil, 0o600); err != nil {
				return err
			}
			if err := edit("b.go", "package x\n")(dir); err != nil {
				return err
			}
		}
		return edit("a.go", guardedFile)(dir)
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.PackageTests = func(context.Context, string, string) (bool, string, error) {
		return false, "", nil // every test passes: the guard is uncovered
	}
	// The lock is lifted at the first clock read after the fix round's checks,
	// the one the scan's failure comes ahead of, so a run that carried on past a
	// failed scan would find the re-review's own diff readable.
	sinceChecks := -1
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		if lock != "" {
			sinceChecks = 0
		}
		return "", "", nil
	}
	deps.Now = func() time.Time {
		switch sinceChecks {
		case -1:
		case 0:
			sinceChecks = 1 // the checks' own timing read
		default:
			sinceChecks = -1
			if err := os.Remove(lock); err != nil {
				t.Error(err)
			}
		}
		return time.Now()
	}
	var logs strings.Builder
	deps.Logger = slog.New(slog.NewTextHandler(writerFunc(func(p []byte) {
		logs.Write(p)
		if strings.Contains(string(p), "reviewFailed") && sinceChecks != -1 {
			// The commit that follows needs the index the failure was held on.
			sinceChecks = -1
			if err := os.Remove(lock); err != nil {
				t.Error(err)
			}
		}
	}), nil))
	review := &fakeAgent{events: reviewEvent("")}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 {
		t.Fatalf("build agent ran %d times, want the build round and one fix round", agent.calls)
	}
	if review.calls != 1 {
		t.Fatalf("review agent ran %d times, want the pass alone: the scan after the fix round failed", review.calls)
	}
	if !strings.Contains(logs.String(), "reviewFailed reason=checks-run") {
		t.Fatalf("logs = %q, want the review to fail on the checks run", logs.String())
	}
	rec := reported.last(t)
	if rec.Ready || !strings.HasPrefix(rec.LoopDetail, "review: ") {
		t.Fatalf("record ready = %v, detail = %q, want a draft naming the failed review", rec.Ready, rec.LoopDetail)
	}
}

// TestPrePRLoopContinuesFromTheRoundASubstitutedFixModelAnswered holds the
// round numbers apart when the first fix round steps to its backup model: the
// backup's step is round 3, so its checks and re-review run as round 3 and the
// next fix round is round 4, each round once, and the rows and the second
// round's cost name the round that did the fixing.
func TestPrePRLoopContinuesFromTheRoundASubstitutedFixModelAnswered(t *testing.T) {
	withFallbacks(t, testFallbackModel)
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{
		edit: edit("version.go", "package x\n"),
		errFn: func(call int) error {
			if call == 2 {
				return errors.New("exit status 1")
			}
			return nil
		},
		stderrFn: func(call int) string {
			if call == 2 {
				return allowanceStderr
			}
			return ""
		},
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{"input":1}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	review := &fakeAgent{eventsFn: func(call int) string {
		if call < 3 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))
	c.Model = DefaultModel()

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 4 {
		t.Fatalf("build agent ran %d times, want the build round, the refused fix attempt, its backup and a second fix round", agent.calls)
	}
	rec := reported.last(t)
	roundsOf := func(p Phase) []int {
		var rounds []int
		for _, st := range rec.Steps {
			if st.Phase == p {
				rounds = append(rounds, st.Round)
			}
		}
		return rounds
	}
	build, reviews := roundsOf(PhaseBuild), roundsOf(PhaseReview)
	if !slices.Equal(build, []int{1, 2, 3, 4}) || !slices.Equal(reviews, []int{1, 3, 4}) {
		t.Fatalf("build rounds = %v, review rounds = %v, want [1 2 3 4] and [1 3 4]: no round number reused", build, reviews)
	}
	if want := []ReviewFinding{{Finding: finding, Resolution: "fixed in round 4", Source: "p/r"}}; !slices.Equal(rec.ReviewFindings, want) {
		t.Fatalf("findings = %+v, want %+v", rec.ReviewFindings, want)
	}
	if rec.ReviewSecondRound == nil || rec.ReviewSecondRound.Round != 4 {
		t.Fatalf("second round cost = %+v, want the round the rows name", rec.ReviewSecondRound)
	}
}

// exitClassifiedAgent classifies its failures by exit code alone, the way a
// harness reads a server error it prints nothing about.
type exitClassifiedAgent struct{ *fakeAgent }

func (exitClassifiedAgent) Classify(_ string, exitErr error) (Outcome, StopReason) {
	var exit *exec.ExitError
	if errors.As(exitErr, &exit) && exit.ExitCode() == 7 {
		return OutcomeInfraFailure, StopModelUnavailable
	}
	return OutcomeAgentFailed, StopAgentExit
}

// exitWith is the *exec.ExitError of a process that exited with code.
func exitWith(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	if err == nil {
		t.Fatalf("exit %d succeeded", code)
	}
	return err
}

func TestReviewMovesToItsBackupWhenTheFirstModelIsUnavailable(t *testing.T) {
	unavailable := exitWith(t, 7)
	review := exitClassifiedAgent{&fakeAgent{
		events: reviewEvent(""),
		errFn: func(call int) error {
			if call == 1 {
				return unavailable
			}
			return nil
		},
	}}
	deps, _, reported := testDeps(validObjects(), &fakeAgent{edit: edit("version.go", "package x\n")})
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))
	c.ReviewModels = []string{"p/r1", "p/r2"}

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	models := stepModels(reported.last(t), PhaseReview)
	if !slices.Equal(models, c.ReviewModels) {
		t.Fatalf("review ran on %v, want %v: the backup completes the review", models, c.ReviewModels)
	}
}

func TestAFailedAgentRunLogsItsExitCodeAndRedactedStderr(t *testing.T) {
	const secret = "sk-live-0123456789"
	agent := &fakeAgent{stderr: "dialling with " + secret + "\nError: server 502", err: exitWith(t, 7)}
	deps, _, _ := testDeps(validObjects(), agent)
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	c := testConfig(t, initRepo(t))
	c.Secrets = []string{secret}

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("the build succeeded, want the agent failure")
	}
	var line struct {
		Msg, Phase, Model, Outcome, Reason, StderrTail string
		ExitCode                                       int
	}
	for l := range strings.Lines(logs.String()) {
		if strings.Contains(l, `"msg":"agentFailed"`) {
			if err := json.Unmarshal([]byte(l), &line); err != nil {
				t.Fatal(err)
			}
		}
	}
	if line.Msg != "agentFailed" {
		t.Fatalf("no agentFailed line in %s", logs.String())
	}
	if line.Phase != string(PhaseBuild) || line.Model != c.Model || line.Outcome != string(OutcomeAgentFailed) ||
		line.Reason != string(StopAgentExit) || line.ExitCode != 7 {
		t.Errorf("agentFailed = %+v, want the build phase, model, classification and exit code 7", line)
	}
	if want := "dialling with [redacted]\nError: server 502"; line.StderrTail != want {
		t.Errorf("stderrTail = %q, want %q", line.StderrTail, want)
	}
}

func TestAFailedAgentRunNeverLogsTheEndOfASecretTheTailCuts(t *testing.T) {
	const secret = "sk-live-0123456789"
	tail := strings.Repeat("y", 2043)
	agent := &fakeAgent{stderr: secret + tail, err: errors.New("exit status 1")}
	deps, _, _ := testDeps(validObjects(), agent)
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	c := testConfig(t, initRepo(t))
	c.Secrets = []string{secret}

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("the build succeeded, want the agent failure")
	}
	if !strings.Contains(logs.String(), `"stderrTail":"`+tail+`"`) {
		t.Fatalf("logs = %s, want a stderr tail of only the bytes after the secret", logs.String())
	}
}

func TestAnAgentFailureWithoutAnExitLogsExitCodeMinusOne(t *testing.T) {
	deps, _, _ := testDeps(validObjects(), &fakeAgent{err: errors.New("could not start")})
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err == nil {
		t.Fatal("the build succeeded, want the agent failure")
	}
	if !strings.Contains(logs.String(), `"msg":"agentFailed"`) || !strings.Contains(logs.String(), `"exitCode":-1`) {
		t.Fatalf("logs = %s, want agentFailed with exitCode -1", logs.String())
	}
}

func TestATimedOutAgentRunLogsWhyItFailed(t *testing.T) {
	deps, _, _ := testDeps(validObjects(), nil)
	deps.Agent = blockingAgent{}
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	c := testConfig(t, initRepo(t))
	c.AgentTimeout = 100 * time.Millisecond

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded past the agent deadline")
	}
	if !strings.Contains(logs.String(), `"msg":"agentFailed"`) || !strings.Contains(logs.String(), `"reason":"`+string(StopAgentTimeout)+`"`) {
		t.Fatalf("logs = %s, want agentFailed naming the timeout", logs.String())
	}
}

func TestRedactedTail(t *testing.T) {
	long := strings.Repeat("a", 3000) + "END"
	for name, tc := range map[string]struct {
		in      string
		limit   int
		secrets []string
		want    string
	}{
		"cut to its end":           {long, 2048, nil, long[len(long)-2048:]},
		"short kept whole":         {"boom", 2048, nil, "boom"},
		"a secret redacted":        {"key=s3cret!", 64, []string{"s3cret"}, "key=[redacted]!"},
		"every occurrence":         {"s3cret s3cret", 64, []string{"s3cret"}, "[redacted] [redacted]"},
		"an empty secret ignored":  {"boom", 64, []string{""}, "boom"},
		"a split secret dropped":   {"xxs3cret tail", 8, []string{"s3cret"}, " tail"},
		"a secret before the tail": {"s3cretxxxxxxxxxx", 4, []string{"s3cret"}, "xxxx"},
		"overlapping secrets":      {"abcd!", 64, []string{"abc", "bcd"}, "[redacted]!"},
		"invalid UTF-8 dropped":    {"é tail", 6, nil, " tail"},
	} {
		t.Run(name, func(t *testing.T) {
			if got := redactedTail([]byte(tc.in), tc.limit, tc.secrets); got != tc.want {
				t.Fatalf("redactedTail = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPrePRLoopStopsWithinTheBuildStageBudget(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		// The first round's checks spend the whole build budget, so the loop
		// stops with the checks still failing rather than rebuilding.
		clock = started.Add(nfr1BuildBudget + time.Minute)
		return checkTest, "still failing", nil
	}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 1 {
		t.Fatalf("build agent ran %d times, want 1: the budget was already spent before a second round", agent.calls)
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatal("ready = true, want false")
	}
	if !strings.Contains(rec.LoopDetail, checkTest) {
		t.Fatalf("loop detail = %q, want it to name the failing gate", rec.LoopDetail)
	}
	for _, st := range rec.Steps {
		if st.Phase == PhaseReview {
			t.Fatalf("the review ran though the checks never passed: %+v", rec.Steps)
		}
	}
}

// TestPrePRLoopStartsNoRoundOnceTheBuildBudgetIsSpent is the boundary the build
// stage's budget is measured on: spent before the first round, it starts none —
// and, matching the plan phase's own gate, stops the run with the build stage's
// budget reason rather than letting it commit an untouched worktree as a
// no-changes success.
func TestPrePRLoopStartsNoRoundOnceTheBuildBudgetIsSpent(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.Now = fakeClockElapsed(time.Now(), nfr1BuildBudget)
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded though the build stage's budget was spent")
	}
	if agent.calls != 0 {
		t.Fatalf("build agent ran %d times, want none: the build stage's budget was spent", agent.calls)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeStopped || rec.StopReason != StopRunBudget || rec.Phase != PhaseBuild {
		t.Fatalf("record = %s/%s at %q, want the build-stage run-budget stop", rec.Outcome, rec.StopReason, rec.Phase)
	}
	if rec.Outcome == OutcomeNoChanges || rec.Outcome == OutcomePROpened {
		t.Fatalf("outcome %s counts as a success; a spent build budget must record a failure", rec.Outcome)
	}
	if !strings.Contains(rec.StopDetail, "the build stage's 90-minute budget was spent") {
		t.Fatalf("stop detail = %q, want it to name the build stage's budget", rec.StopDetail)
	}
}

// TestReviewKeepsItsOwnBudgetOnceTheBuildStageSpentItsOwn is the case the stage
// split exists for: the check loop spends the whole build budget, and the review
// still runs its pass, fix round and re-review on its own budget, measured from
// where it begins.
func TestReviewKeepsItsOwnBudgetOnceTheBuildStageSpentItsOwn(t *testing.T) {
	const finding = "version.go:1 the change is wrong"
	buildAgent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), buildAgent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		// The round's checks pass, with the build stage's budget already spent
		// by the time the review begins.
		clock = started.Add(nfr1BuildBudget + time.Minute)
		return "", "", nil
	}
	review := &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if len(review.deadlines) == 0 {
		t.Fatal("the review ran no pass")
	}
	if got := time.Until(review.deadlines[0]); got < 22*time.Minute-2*time.Second || got > 22*time.Minute+2*time.Second {
		t.Fatalf("the review pass is bounded by %s, want the review's 22 minutes, not the %s default", got, defaultAgentTimeout)
	}
	if buildAgent.calls != 2 {
		t.Fatalf("build agent ran %d times, want the build round and the fix round", buildAgent.calls)
	}
	if review.calls != 2 {
		t.Fatalf("review agent ran %d times, want the pass and the re-review", review.calls)
	}
	rec := reported.last(t)
	if !rec.Ready {
		t.Fatalf("ready = false (%q), want the review to have run clean within its own budget", rec.LoopDetail)
	}
}

// TestReviewDraftsWhenItsOwnBudgetIsSpent covers the review cut short by its own
// budget: nothing was done about the findings, so they stay open and the detail
// names the stage that ran out, which the PR turns into a draft.
func TestReviewDraftsWhenItsOwnBudgetIsSpent(t *testing.T) {
	const finding = "version.go:1 the change is wrong"
	buildAgent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), buildAgent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	review := &fakeAgent{events: reviewEvent(finding), edit: func(string) error {
		// The pass spends the whole review budget before the fix round.
		clock = runCapSpentAt(started)
		return nil
	}}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if buildAgent.calls != 1 {
		t.Fatalf("build agent ran %d times, want the build round alone: no review budget was left for a fix round", buildAgent.calls)
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatal("ready = true, want false: the fix round never ran")
	}
	if !strings.Contains(rec.LoopDetail, "the review stage's") ||
		!strings.Contains(rec.LoopDetail, "budget was spent") {
		t.Fatalf("loop detail = %q, want it to name the review stage's budget", rec.LoopDetail)
	}
	if !strings.Contains(rec.LoopDetail, finding) {
		t.Fatalf("loop detail = %q, want it to carry the finding", rec.LoopDetail)
	}
}

// runCapSpentAt is the instant the run has spent everything the cap leaves it
// after the commit reserve — the point from which a review stage that began
// while the cap still had more than its floor to give has spent its budget.
func runCapSpentAt(started time.Time) time.Time {
	return started.Add(nfr1RunCap - nfr1CommitReserve)
}

// runCapReachedAt is the instant the run cap itself is spent, after which not
// even the commit reserve has room for a repair round.
func runCapReachedAt(started time.Time) time.Time {
	return started.Add(nfr1RunCap)
}

// reviewFloorStart is the clock at which a review begins on its floor: the run's
// start plus the build stage's whole budget.
func reviewFloorStart(started time.Time) time.Time {
	return started.Add(nfr1BuildBudget + time.Minute)
}

// reviewFloorSpent is the clock at which that review has spent all but left of
// its floor.
func reviewFloorSpent(started time.Time, left time.Duration) time.Time {
	return reviewFloorStart(started).Add(nfr1ReviewFloor - left)
}

// TestReviewPassIsBoundedByWhatTheRunCapLeavesAfterTheBuild is AC1's wiring:
// the review pass's deadline is the budget the run cap leaves, measured from
// the run's own start (reviewBudget's arithmetic is its own table test).
func TestReviewPassIsBoundedByWhatTheRunCapLeavesAfterTheBuild(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, _ := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		// The build and its checks are done 85 minutes into the run.
		clock = started.Add(85 * time.Minute)
		return "", "", nil
	}
	review := &fakeAgent{events: reviewEvent("")}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if len(review.deadlines) != 1 {
		t.Fatalf("the review ran %d passes, want 1", len(review.deadlines))
	}
	// The 120-minute cap less the 85 spent and the 8-minute commit reserve.
	if got := time.Until(review.deadlines[0]); got < 27*time.Minute-2*time.Second || got > 27*time.Minute+2*time.Second {
		t.Fatalf("the review pass is bounded by %s, want the 27 minutes the cap leaves after the build's 85", got)
	}
}

// TestPrePRLoopStartsNoFixRoundWithUnderThreeMinutesLeft is AC2's fix-round
// half: a pass that leaves the review stage two minutes starts no round, because
// that round's deadline would be those two minutes and the run would record an
// agent timeout for what is really the stage's budget running out.
func TestPrePRLoopStartsNoFixRoundWithUnderThreeMinutesLeft(t *testing.T) {
	const finding = "version.go:1 the change is wrong"
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		if checks == 1 {
			// The build stage's whole budget is spent, so the review starts on its
			// floor.
			clock = reviewFloorStart(started)
		}
		return "", "", nil
	}
	review := &fakeAgent{events: reviewEvent(finding), edit: func(string) error {
		// The pass leaves a minute less than a call needs to start.
		clock = reviewFloorSpent(started, reviewStartRoom-time.Minute)
		return nil
	}}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 1 {
		t.Fatalf("build agent ran %d times, want the build round alone: two minutes cannot start a fix round", agent.calls)
	}
	rec := reported.last(t)
	if rec.Outcome == OutcomeAgentFailed || rec.StopReason == StopAgentTimeout {
		t.Fatalf("record = %s/%s, want no agent timeout: the review stage's budget ran out", rec.Outcome, rec.StopReason)
	}
	if rec.Ready {
		t.Fatal("ready = true, want false: nothing was done about the finding")
	}
	if !strings.Contains(rec.LoopDetail, "fix round skipped") ||
		!strings.Contains(rec.LoopDetail, "the review stage's 22-minute budget was spent") {
		t.Fatalf("loop detail = %q, want the skipped fix round to name the spent budget", rec.LoopDetail)
	}
}

// TestPrePRLoopNamesTheExtendedReviewBudgetWhenItIsSpent is AC2's label with a
// review stage a run that finished its build early left more than its floor: the
// refusal names those 82 minutes, not the 22 the stage gets at its floor.
func TestPrePRLoopNamesTheExtendedReviewBudgetWhenItIsSpent(t *testing.T) {
	const finding = "version.go:1 the change is wrong"
	const builtIn = 30 * time.Minute
	// What the cap leaves a review that begins after those 30 minutes.
	const budget = nfr1RunCap - builtIn - nfr1CommitReserve
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		if checks == 1 {
			// The build and its checks finish 30 minutes into the run, so the
			// review begins with what the cap still leaves it.
			clock = started.Add(builtIn)
		}
		return "", "", nil
	}
	review := &fakeAgent{events: reviewEvent(finding), edit: func(string) error {
		// The pass spends all but a minute less than a call needs to start.
		clock = started.Add(builtIn).Add(budget - reviewStartRoom + time.Minute)
		return nil
	}}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 1 {
		t.Fatalf("build agent ran %d times, want the build round alone: no room was left for a fix round", agent.calls)
	}
	rec := reported.last(t)
	if rec.Ready {
		t.Fatal("ready = true, want false: nothing was done about the finding")
	}
	if !strings.Contains(rec.LoopDetail, "the review stage's 82-minute budget was spent") {
		t.Fatalf("loop detail = %q, want the refusal to name the 82 minutes the cap left this review", rec.LoopDetail)
	}
}

// TestPrePRLoopStartsAFixRoundOnTheThreeMinuteFloor is AC2's boundary: three
// minutes left is enough to start a round, and the round is bounded by those
// three rather than by the default agent timeout.
func TestPrePRLoopStartsAFixRoundOnTheThreeMinuteFloor(t *testing.T) {
	const finding = "version.go:1 the change is wrong"
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, _ := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		if checks == 1 {
			clock = reviewFloorStart(started)
		}
		return "", "", nil
	}
	review := &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}
	review.edit = func(string) error {
		if review.calls == 1 {
			// The pass leaves exactly the room a call needs to start.
			clock = reviewFloorSpent(started, reviewStartRoom)
		}
		return nil
	}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 {
		t.Fatalf("build agent ran %d times, want the fix round too: three minutes is enough to start one", agent.calls)
	}
	if got := time.Until(agent.deadlines[1]); got < 3*time.Minute-2*time.Second || got > 3*time.Minute+2*time.Second {
		t.Fatalf("the fix round is bounded by %s, want the 3 minutes the review had left", got)
	}
}

// stageEndingAgent is a fakeAgent whose call-th call spends what is left of the
// review stage, by running spend, and then waits out its own deadline.
type stageEndingAgent struct {
	*fakeAgent
	call  int
	spend func()
}

func (a stageEndingAgent) Run(ctx context.Context, dir, session, prompt, rules string, stdout, stderr io.Writer) error {
	if err := a.fakeAgent.Run(ctx, dir, session, prompt, rules, stdout, stderr); err != nil {
		return err
	}
	if a.calls != a.call {
		return nil
	}
	a.spend()
	<-ctx.Done()
	return ctx.Err()
}

// assertReviewBudgetRecorded checks a review that timed out as its stage's
// budget ran out is recorded as that budget, never as an agent timeout.
func assertReviewBudgetRecorded(t *testing.T, rec Summary, logs string) {
	t.Helper()
	if rec.Ready {
		t.Fatal("ready = true, want false: the review stage ran out")
	}
	if !strings.Contains(rec.LoopDetail, "the review stage's 22-minute budget was spent") ||
		strings.Contains(rec.LoopDetail, "agent exceeded") {
		t.Fatalf("loop detail = %q, want the review stage's spent budget, not an agent timeout", rec.LoopDetail)
	}
	if !strings.Contains(logs, `"msg":"reviewFailed","reason":"`+string(StopRunBudget)+`"`) {
		t.Fatalf("logs = %s, want reviewFailed naming the run budget", logs)
	}
}

// TestFixRoundTimingOutAtTheStageEndRecordsTheReviewBudget is AC2 through the
// loop: a fix round that times out once the clock reaches the review stage's
// end records the stage's budget as spent.
func TestFixRoundTimingOutAtTheStageEndRecordsTheReviewBudget(t *testing.T) {
	t.Parallel()
	started := time.Now()
	clock := started
	agent := stageEndingAgent{fakeAgent: &fakeAgent{edit: edit("version.go", "package x\n")}, call: 2,
		spend: func() { clock = reviewFloorSpent(started, 0) }}
	deps, _, reported := testDeps(validObjects(), agent.fakeAgent)
	deps.Agent = agent
	deps.Now = func() time.Time { return clock }
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		if checks == 1 {
			clock = reviewFloorStart(started)
		}
		return "", "", nil
	}
	deps.ReviewAgent = &fakeAgent{events: reviewEvent("version.go:1 the change is wrong")}
	c := testConfig(t, initRepo(t))
	c.AgentTimeout = loadSafeAgentTimeout

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 {
		t.Fatalf("build agent ran %d times, want the build round and the fix round", agent.calls)
	}
	assertReviewBudgetRecorded(t, reported.last(t), logs.String())
}

// TestBackupReviewModelTimingOutAtTheStageEndRecordsTheReviewBudget is AC2 on
// the substitution path: the first review model fails within its allowance, and
// the backup, whose deadline is what the stage has left, times out at the
// stage's end — the budget ran out, not the backup's allowance.
func TestBackupReviewModelTimingOutAtTheStageEndRecordsTheReviewBudget(t *testing.T) {
	t.Parallel()
	started := time.Now()
	clock := started
	deps, _, reported := testDeps(validObjects(), &fakeAgent{edit: edit("version.go", "package x\n")})
	deps.Now = func() time.Time { return clock }
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		clock = reviewFloorStart(started)
		return "", "", nil
	}
	review := stageEndingAgent{fakeAgent: &fakeAgent{
		events: reviewEvent(""),
		errFn: func(call int) error {
			if call == 1 {
				return errors.New("exit status 1")
			}
			return nil
		},
		stderrFn: func(call int) string {
			if call == 1 {
				return allowanceStderr
			}
			return ""
		},
	}, call: 2, spend: func() { clock = reviewFloorSpent(started, 0) }}
	deps.ReviewAgent = review
	c := testConfig(t, initRepo(t))
	c.ReviewModels = []string{"p/r1", "p/r2"}
	c.AgentTimeout = loadSafeAgentTimeout

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if review.calls != 2 {
		t.Fatalf("review agent ran %d times, want the first model and its backup", review.calls)
	}
	assertReviewBudgetRecorded(t, reported.last(t), logs.String())
}

// TestPostFixChecksStopAtTheReviewStageEnd bounds the checks after a fix round
// by what the review stage has left, so they cannot run into the commit
// reserve, and records the stage's budget as spent when they hit that bound.
func TestPostFixChecksStopAtTheReviewStageEnd(t *testing.T) {
	started := time.Now()
	clock := started
	agent := &fakeAgent{}
	agent.edit = func(dir string) error {
		if agent.calls == 2 {
			// The fix round leaves the stage a moment, which the checks overrun.
			clock = reviewFloorSpent(started, 100*time.Millisecond)
		}
		return edit("version.go", "package x\n")(dir)
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.Now = func() time.Time { return clock }
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	checks := 0
	deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
		checks++
		if checks == 1 {
			clock = reviewFloorStart(started)
			return "", "", nil
		}
		if _, ok := ctx.Deadline(); !ok {
			return "", "", nil
		}
		<-ctx.Done()
		return "", "", ctx.Err()
	}
	deps.ReviewAgent = &fakeAgent{events: reviewEvent("version.go:1 the change is wrong")}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if checks != 2 {
		t.Fatalf("checks ran %d times, want the build's and the fix round's", checks)
	}
	assertReviewBudgetRecorded(t, reported.last(t), logs.String())
}

// fakeClockElapsed returns a Now func whose first call anchors sum.StartedAt
// at started, and every later call reports elapsed further on — simulating a
// meaningful fraction of NFR-1's window already spent by the phases that ran
// before the call under test, regardless of how many Now calls land in between.
func fakeClockElapsed(started time.Time, elapsed time.Duration) func() time.Time {
	first := true
	return func() time.Time {
		if first {
			first = false
			return started
		}
		return started.Add(elapsed)
	}
}

// assertBoundedByRemainingBudget asserts a call's deadline reflects what
// remained of the build stage's budget, want, not the full defaultAgentTimeout
// — the regression for round 1 and the plan phase both having ignored NFR-1's
// budget entirely.
func assertBoundedByRemainingBudget(t *testing.T, deadline time.Time, want time.Duration) {
	t.Helper()
	if deadline.IsZero() {
		t.Fatal("the call recorded no deadline")
	}
	got := time.Until(deadline)
	if diff := got - want; diff < -2*time.Second || diff > 2*time.Second {
		t.Fatalf("timeout = %s, want ~%s (the remaining NFR-1 budget, not the full %s default)", got, want, defaultAgentTimeout)
	}
}

func TestPrePRLoopBoundsRound1ToTheRemainingNFR1Budget(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, _ := testDeps(validObjects(), agent)
	elapsed := 50 * time.Minute
	deps.Now = fakeClockElapsed(time.Now(), elapsed)
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if len(agent.deadlines) == 0 {
		t.Fatal("round 1 recorded no deadline")
	}
	assertBoundedByRemainingBudget(t, agent.deadlines[0], 40*time.Minute)
}

func TestBuildBoundsThePlanPhaseCallToTheRemainingNFR1Budget(t *testing.T) {
	planAgent := &fakeAgent{events: planEvent("```plan-files\nversion.go\n```")}
	buildAgent := &fakeAgent{edit: edit("version.go", "package x\n")}
	objects := validObjects()
	objects["projections/"+testSHA+"/"+planProjectionFile] = []byte("# Plan rules\n\n" + ticketSentinel)
	deps, _, _ := testDeps(objects, buildAgent)
	deps.PlanAgent = planAgent
	elapsed := 50 * time.Minute
	deps.Now = fakeClockElapsed(time.Now(), elapsed)
	c := testConfig(t, initRepo(t))
	c.Ticket.Size = "M"

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if len(planAgent.deadlines) == 0 {
		t.Fatal("the plan phase recorded no deadline")
	}
	assertBoundedByRemainingBudget(t, planAgent.deadlines[0], 40*time.Minute)
}

// TestBuildStartsNoPlanRoundOnceTheBuildBudgetIsSpent is AC6 at the plan phase:
// the build stage's budget is spent before the plan call, so the plan agent
// never runs — rather than running with the full default timeout.
func TestBuildStartsNoPlanRoundOnceTheBuildBudgetIsSpent(t *testing.T) {
	planAgent := &fakeAgent{events: planEvent("```plan-files\nversion.go\n```")}
	objects := validObjects()
	objects["projections/"+testSHA+"/"+planProjectionFile] = []byte("# Plan rules\n\n" + ticketSentinel)
	deps, _, reported := testDeps(objects, &fakeAgent{edit: edit("version.go", "package x\n")})
	deps.PlanAgent = planAgent
	deps.Now = fakeClockElapsed(time.Now(), nfr1BuildBudget)
	c := testConfig(t, initRepo(t))
	c.Ticket.Size = "M"

	_, err := Build(context.Background(), deps, c)
	if err == nil {
		t.Fatal("Build succeeded though the plan phase had no budget")
	}
	if planAgent.calls != 0 {
		t.Fatalf("plan agent ran %d times, want none: the build stage's budget was spent", planAgent.calls)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeStopped || rec.StopReason != StopRunBudget {
		t.Fatalf("record = %s/%s, want the run-budget stop", rec.Outcome, rec.StopReason)
	}
}

// TestPrePRLoopWarnsWhenARoundPastTheFirstReportsNoSessionID is the
// regression for a round silently losing session continuity: the agent's own
// event stream carries no sessionID on round 2, so the *next* round would
// start a brand-new session with none of this run's history — a real
// occurrence must surface in the summary rather than degrade silently.
func TestPrePRLoopWarnsWhenARoundPastTheFirstReportsNoSessionID(t *testing.T) {
	agent := &fakeAgent{
		edit: edit("version.go", "package x\n"),
		eventsFn: func(call int) string {
			if call == 1 {
				return `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n"
			}
			return `{"type":"step_finish","part":{"tokens":{}}}` + "\n" // round 2: no sessionID
		},
	}
	deps, _, reported := testDeps(validObjects(), agent)
	calls := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		calls++
		if calls == 1 {
			return checkVet, "vet failed", nil
		}
		return "", "", nil
	}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 2 {
		t.Fatalf("build agent ran %d times, want 2", agent.calls)
	}
	rec := reported.last(t)
	if !strings.Contains(rec.UsageWarning, "round 2") {
		t.Fatalf("usage warning = %q, want it to note round 2's missing session id", rec.UsageWarning)
	}
}

// TestPrePRLoopStillCommitsAsADraftWhenTheReviewPassFails is the regression
// for Fix 1 making the review pass reachable: before it, the review always
// saw an empty diff, so a malformed response was near-unreachable. Now that
// it sees real content, a response with no review-findings block is a real
// failure mode, and it must not discard the build's own edits.
func TestPrePRLoopStillCommitsAsADraftWhenTheReviewPassFails(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n")}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{events: `{"type":"text","part":{"type":"text","text":"looks fine, no block here"}}` + "\n"}
	c := testConfig(t, initRepo(t))

	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Changed {
		t.Fatal("Build discarded the build's edits when the review pass failed")
	}
	if reported.last(t).Ready {
		t.Fatal("ready = true, want false: the review pass never produced a verdict")
	}
	if !strings.Contains(res.LoopDetail, "review") {
		t.Fatalf("loop detail = %q, want it to name the review failure", res.LoopDetail)
	}
	if agent.calls != 1 {
		t.Fatalf("build agent ran %d times, want 1: a review-phase failure gets no fix round", agent.calls)
	}
	rec := reported.last(t)
	if rec.Outcome != OutcomeBuilt || rec.Phase != PhaseCommit {
		t.Fatalf("record = %s at %s, want built at commit despite the review failure", rec.Outcome, rec.Phase)
	}
	var phases []Phase
	for _, st := range rec.Steps {
		phases = append(phases, st.Phase)
	}
	if !slices.Equal(phases, []Phase{PhaseBuild, PhaseReview}) {
		t.Fatalf("steps = %v, want the build round then the failed review attempt", phases)
	}
}

func TestClassifyAgentFailureFallsBackToTheAssumedMarkers(t *testing.T) {
	dir := t.TempDir()
	write := func(content string) string {
		path := filepath.Join(dir, "stderr-"+strings.ReplaceAll(content, " ", "_"))
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for _, tt := range []struct {
		name        string
		provider    string
		path        string
		wantOut     Outcome
		wantReason  StopReason
		wantSetting string
	}{
		{"an allowance marker", "p", write("Error: allowance exhausted"), OutcomeBudgetStop, StopAllowanceExhausted, ""},
		{"a case-insensitive marker", "p", write("QUOTA EXCEEDED for this account"), OutcomeBudgetStop, StopAllowanceExhausted, ""},
		{"an availability marker", "p", write("Error: no endpoints found for this model"), OutcomeInfraFailure, StopModelUnavailable, ""},
		{"a region setting marker", "opencode-go", write("400 This Go model is hosted outside Europe and the United States"),
			OutcomeStopped, StopProviderSetting, "Privacy > Regions: Global"},
		{"a training setting marker", "opencode-go", write("400 This Go model trains on request data"),
			OutcomeStopped, StopProviderSetting, "Privacy > Allow paid endpoints that train on request data"},
		{"another provider's setting marker", "gemini", write("400 This Go model trains on request data"),
			OutcomeAgentFailed, StopAgentExit, ""},
		{"an ordinary failure", "p", write("panic: nil pointer"), OutcomeAgentFailed, StopAgentExit, ""},
		{"an unreadable file", "p", filepath.Join(dir, "does-not-exist"), OutcomeAgentFailed, StopAgentExit, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			gotOut, gotReason, gotSetting := classifyAgentFailure(&fakeAgent{}, tt.provider, tt.path, nil)
			if gotOut != tt.wantOut || gotReason != tt.wantReason || gotSetting != tt.wantSetting {
				t.Fatalf("classifyAgentFailure = %s/%s %q, want %s/%s %q", gotOut, gotReason, gotSetting, tt.wantOut, tt.wantReason, tt.wantSetting)
			}
		})
	}
}

func TestTruncateCapsOnRuneBoundaryAndClampsANonPositiveLimit(t *testing.T) {
	for _, tc := range []struct {
		in   string
		n    int
		want string
	}{
		{"abc", 5, "abc"},
		{"abcdef", 3, "abc…"},
		{"éé", 3, "é…"},
		{"a\xffb", 5, "a\uFFFDb"},
		{"abc", 3, "abc"},
		{"héllo", 2, "h…"},
		{"abc", 0, "…"},
		{"abc", -1, "…"},
		{"", -1, ""},
		{"abc", math.MinInt, "…"},
		{"", math.MinInt, ""},
	} {
		got := truncate(tc.in, tc.n)
		if got != tc.want || !utf8.ValidString(got) {
			t.Errorf("truncate(%q, %d) = %q, want %q", tc.in, tc.n, got, tc.want)
		}
	}
}

func TestModelPatternAcceptsProviderIDs(t *testing.T) {
	for _, model := range []string{"opencode-go/deepseek-v4.1-flash", "openrouter/deepseek/deepseek-v4:free", "opencode-go/muse-ember-1.1"} {
		if !modelPattern.MatchString(model) {
			t.Errorf("rejected %q", model)
		}
	}
}

func TestProviderIsTheModelsPrefixBeforeItsFirstSlash(t *testing.T) {
	for _, tt := range []struct{ model, want string }{
		{"opencode-go/deepseek-v4.1-flash", "opencode-go"},
		{"openrouter/deepseek/deepseek-v4:free", "openrouter"},
		{"noslash", "noslash"},
	} {
		if got := Provider(tt.model); got != tt.want {
			t.Errorf("Provider(%q) = %q, want %q", tt.model, got, tt.want)
		}
	}
}

type blockingAgent struct{}

func (blockingAgent) Run(ctx context.Context, _, _, _, _ string, stdout, _ io.Writer) error {
	if _, err := io.WriteString(stdout, "{}\n"); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestBuildStopsTheAgentAtItsDeadline(t *testing.T) {
	deps, completions, reported := testDeps(validObjects(), nil)
	deps.Agent = blockingAgent{}
	c := testConfig(t, initRepo(t))
	c.AgentTimeout = 100 * time.Millisecond

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded past the agent deadline")
	}
	rec := reported.last(t)
	if rec.StopReason != StopAgentTimeout {
		t.Fatalf("reason = %s", rec.StopReason)
	}
	if len(rec.Steps) != 1 {
		t.Fatalf("steps = %+v, want exactly one", rec.Steps)
	}
	if _, ok := completions[rec.Steps[0].CompletionsObject]; !ok {
		t.Fatal("completions were not uploaded after the deadline")
	}
}

func TestBuildUploadsCompletionsEvenWhenUsageCannotBeSummed(t *testing.T) {
	old := maxEventLine
	maxEventLine = 16
	t.Cleanup(func() { maxEventLine = old })
	longLine := strings.Repeat("x", 64) + "\n"

	tests := []struct {
		name       string
		agentErr   error
		wantReason StopReason
	}{
		{"agent succeeded", nil, ""},
		{"agent failed too", errors.New("exit status 1"), StopAgentExit},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent := &fakeAgent{events: longLine, err: tt.agentErr}
			deps, completions, reported := testDeps(validObjects(), agent)
			c := testConfig(t, initRepo(t))

			_, _ = Build(context.Background(), deps, c)
			rec := reported.last(t)
			if len(rec.Steps) != 1 {
				t.Fatalf("steps = %+v, want exactly one", rec.Steps)
			}
			if got := completions[rec.Steps[0].CompletionsObject]; string(got) != longLine {
				t.Fatalf("completions = %q", got)
			}
			if rec.UsageWarning == "" || rec.StopReason != tt.wantReason {
				t.Fatalf("warning %q, reason %q", rec.UsageWarning, rec.StopReason)
			}
		})
	}
}

func TestBuildRefusesToBundleASecret(t *testing.T) {
	const secret = "sk-live-abcdef"
	agent := &fakeAgent{edit: func(dir string) error {
		return os.WriteFile(filepath.Join(dir, "cfg.go"), []byte(`var k = "`+secret+`"`), 0o600)
	}}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	c.Secrets = []string{"sk-absent-from-the-branch", secret}

	res, err := Build(context.Background(), deps, c)
	if err == nil || res.Changed {
		t.Fatal("Build bundled a branch holding the secret")
	}
	rec := reported.last(t)
	if rec.StopReason != StopSecretInBranch || strings.Contains(rec.StopDetail, secret) {
		t.Fatalf("reason %s, detail %q", rec.StopReason, rec.StopDetail)
	}
	if _, err := os.Stat(filepath.Join(c.TempDir, "wingman.bundle")); err == nil {
		t.Fatal("a bundle was written")
	}
}

type panickingAgent struct{}

func (panickingAgent) Run(context.Context, string, string, string, string, io.Writer, io.Writer) error {
	panic("boom")
}

func TestBuildReportsAPanicThenRepanics(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), nil)
	deps.Agent = panickingAgent{}
	c := testConfig(t, initRepo(t))

	defer func() {
		if recover() == nil {
			t.Fatal("Build swallowed the panic")
		}
		rec := reported.last(t)
		if rec.Outcome != OutcomeInfraFailure || rec.StopReason != StopPanic {
			t.Fatalf("record = %s/%s", rec.Outcome, rec.StopReason)
		}
	}()
	_, _ = Build(context.Background(), deps, c)
}

// TestRunWorkflowChecksTheBranchPattern holds the shell checks to the same
// pattern the runner's own check (ValidBranch) applies before git is handed a
// branch name from the model job.
func TestRunWorkflowChecksTheBranchPattern(t *testing.T) {
	// run.yml's are pr-meta's two, shots' and pr's.
	for file, want := range map[string]int{"run.yml": 4, "check.yml": 1} {
		yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", file))
		if err != nil {
			t.Fatal(err)
		}
		if n := strings.Count(string(yml), `[[ "$BRANCH" =~ `+branchPattern); n != want {
			t.Errorf("%s checks the branch pattern %d times, want %d", file, n, want)
		}
	}
}

// TestTheModelWorkflowCapsTheBuildAtNFR1RunCap holds the job that runs a build to
// the cap the runner enforces itself. They are the same number by construction:
// a job that kills the run earlier loses the review the runner still had budget
// for, and one that allows longer lets the runner overrun its own cap.
func TestTheModelWorkflowCapsTheBuildAtNFR1RunCap(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "model.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := jobTimeout(t, "model.yml", string(raw), "build"); got != nfr1RunCap {
		t.Fatalf("model.yml's build job allows %s, want the runner's own cap %s", got, nfr1RunCap)
	}
}

// TestTheRebaseRepairStepOutlastsTheRoundItBacksUp holds the repair step's own
// timeout above the repair's own total limit with a margin for the container
// starts and the cleanup, so the step never kills a repair its own limits still
// allow, that total above what a repair with no generated file needs, and the
// job's timeout above the step's.
func TestTheRebaseRepairStepOutlastsTheRoundItBacksUp(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "rebase-repair.yml"))
	if err != nil {
		t.Fatal(err)
	}
	yml := string(raw)
	i := strings.Index(yml, "        name: Run the repair round\n")
	if i < 0 {
		t.Fatal("rebase-repair.yml has no repair step")
	}
	step, _, _ := strings.Cut(yml[i:], "        run: |")
	j := strings.Index(step, "timeout-minutes: ")
	if j < 0 {
		t.Fatal("the repair step declares no timeout-minutes")
	}
	line, _, _ := strings.Cut(step[j+len("timeout-minutes: "):], "\n")
	n, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("the repair step's timeout-minutes %q is not a whole number of minutes", line)
	}
	stepTimeout := time.Duration(n) * time.Minute
	const margin = 3 * time.Minute
	if floor := rebaseRepairTotalLimit + margin; stepTimeout < floor {
		t.Fatalf("the repair step allows %s, want at least the repair's own limit and a %s margin, %s", stepTimeout, margin, floor)
	}
	if floor := rebaseRepairFetchTimeout + rebaseRepairLimit + rebaseRepairGenerateLimit; rebaseRepairTotalLimit < floor {
		t.Fatalf("the repair allows itself %s, want at least the fetches, the agent budget and the generate limit, %s",
			rebaseRepairTotalLimit, floor)
	}
	job := jobTimeout(t, "rebase-repair.yml", yml, "repair")
	if job <= stepTimeout {
		t.Fatalf("the repair job allows %s, want more than its repair step's %s", job, stepTimeout)
	}
	if job != rebaseRepairJobTimeout {
		t.Fatalf("the repair job allows %s, want rebaseRepairJobTimeout %s, which bounds the recorded time", job, rebaseRepairJobTimeout)
	}
}

// TestTheFixRoundWorkflowCapsTheLoopAtTheFixRoundsBudget holds the job that runs
// the fix-round loop to the budget the loop enforces itself, so the job neither
// kills a loop with budget left nor outlives it.
func TestTheFixRoundWorkflowCapsTheLoopAtTheFixRoundsBudget(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "fix-round.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if got := jobTimeout(t, "fix-round.yml", string(raw), "round"); got != fixRoundsBudget {
		t.Fatalf("fix-round.yml's round job allows %s, want the loop's own budget %s", got, fixRoundsBudget)
	}
}

// jobSection is the named job's text in a workflow file, up to the next job.
func jobSection(t *testing.T, file, yml, job string) string {
	t.Helper()
	i := strings.Index(yml, "\n  "+job+":\n")
	if i < 0 {
		t.Fatalf("%s declares no %s job", file, job)
	}
	rest := yml[i+1:]
	if loc := regexp.MustCompile(`\n  [a-z0-9-]+:\n`).FindStringIndex(rest[1:]); loc != nil {
		rest = rest[:loc[0]+1]
	}
	return rest
}

// TestTheRunWorkflowHandsTheFixLoopItsStartAndItsLastReview holds the two values
// the fix loop's runner commands read from the workflows: round 1 starts the
// loop's budget at the PR's opening time, and the record job passes the last
// await's findings so the last round reads as reviewed.
func TestTheRunWorkflowHandsTheFixLoopItsStartAndItsLastReview(t *testing.T) {
	read := func(name string) string {
		raw, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	run, round := read("run.yml"), read("fix-round.yml")

	const started = "started: ${{ needs.pr.outputs.opened_at }}"
	if !strings.Contains(jobSection(t, "run.yml", run, "round-1"), started) {
		t.Error("run.yml's round-1 does not pass the PR's opened_at as started")
	}
	for _, job := range []string{"round-2", "round-3"} {
		if strings.Contains(jobSection(t, "run.yml", run, job), "started:") {
			t.Errorf("run.yml's %s passes started, want it read from the state artifact", job)
		}
	}
	roundStep := jobSection(t, "fix-round.yml", round, "round")
	for _, want := range []string{"STARTED: ${{ inputs.started }}", `started=(-started "$STARTED")`, `"${started[@]}"`} {
		if !strings.Contains(roundStep, want) {
			t.Errorf("fix-round.yml's round job lacks %q", want)
		}
	}

	record := jobSection(t, "run.yml", run, "record-fix-rounds")
	const findings = "AWAIT_FINDINGS: ${{ needs.round-3.outputs.findings || needs.round-2.outputs.findings || " +
		"needs.round-1.outputs.findings || needs.await-0.outputs.findings }}"
	if !strings.Contains(record, findings) {
		t.Error("run.yml's record-fix-rounds does not collect the last await's findings")
	}
	if !strings.Contains(record, `-await-findings "$AWAIT_FINDINGS"`) {
		t.Error("run.yml's record-fix-rounds does not pass the findings to record-fix-rounds")
	}
}

// jobTimeout is the timeout-minutes of the named job in the workflow file.
func jobTimeout(t *testing.T, file, yml, job string) time.Duration {
	t.Helper()
	i := strings.Index(yml, "\n  "+job+":\n")
	if i < 0 {
		t.Fatalf("%s declares no %s job", file, job)
	}
	j := strings.Index(yml[i:], "timeout-minutes: ")
	if j < 0 {
		t.Fatalf("%s's %s job declares no timeout-minutes", file, job)
	}
	line, _, _ := strings.Cut(yml[i+j+len("timeout-minutes: "):], "\n")
	n, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("%s's %s job timeout-minutes %q is not a whole number of minutes", file, job, line)
	}
	return time.Duration(n) * time.Minute
}

// inputDefault is the first default declared after a workflow input's name, or
// "" when the input or its default is missing.
func inputDefault(yml, input string) string {
	i := strings.Index(yml, input+":\n")
	if i < 0 {
		return ""
	}
	rest := yml[i:]
	j := strings.Index(rest, "default: ")
	if j < 0 {
		return ""
	}
	line, _, _ := strings.Cut(rest[j+len("default: "):], "\n")
	return line
}

func TestWorkflowsCarryThePlanModelsFromTheDefaultToTheRunner(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, name := range []string{"run.yml", "plan-smoke.yml"} {
		if got := inputDefault(read(name), "plan_models"); got != DefaultPlanModel() {
			t.Errorf("%s: the plan_models input defaults to %q, want %s", name, got, DefaultPlanModel())
		}
	}
	for _, name := range []string{"run.yml", "review-smoke.yml"} {
		if got, want := inputDefault(read(name), "review_models"), strings.Join(DefaultReviewModels(), ","); got != want {
			t.Errorf("%s: the review_models input defaults to %q, want %s", name, got, want)
		}
	}
	// pr-review.yml takes its models from a repository variable that can be
	// unset, so its own fallback has to stay a list the runner accepts — one
	// naming the build model or a fallback of it is refused outright, and the
	// review then posts "no verdict: failed" without attempting a model.
	if want := "${{ vars.WINGMAN_PR_REVIEW_MODELS || '" + strings.Join(DefaultReviewModels(), ",") + "' }}"; !strings.Contains(read("pr-review.yml"), want) {
		t.Errorf("pr-review.yml: the MODELS fallback is not %q, so an unset WINGMAN_PR_REVIEW_MODELS would break every review", want)
	}
	if !strings.Contains(read("run.yml"), "plan_models: ${{ needs.ticket.outputs.override_plan_models || inputs.plan_models }}") {
		t.Error("run.yml does not pass plan_models to model.yml")
	}
	if !strings.Contains(read("model.yml"), `-plan-models "$PLAN_MODELS"`) {
		t.Error("model.yml does not pass plan_models to the runner")
	}
}

// TestWorkflowsHandTheTicketOffAsAnArtifactNotAJobOutput guards against a
// GitHub limit: it drops any job output holding a value masked in that job, so
// the ticket travels as a file the ticket job uploads and the model job
// downloads, never as a job output or a job input.
func TestWorkflowsHandTheTicketOffAsAnArtifactNotAJobOutput(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	run := read("run.yml")
	for _, want := range []string{
		`-out "$RUNNER_TEMP/ticket.json"`,
		"name: ticket\n",
		"path: ${{ runner.temp }}/ticket.json",
	} {
		if !strings.Contains(run, want) {
			t.Errorf("run.yml lacks %q", want)
		}
	}
	for _, gone := range []string{"steps.read.outputs.ticket", "needs.ticket.outputs.ticket"} {
		if strings.Contains(run, gone) {
			t.Errorf("run.yml still passes the ticket as a job output: %q", gone)
		}
	}
	model := read("model.yml")
	for _, want := range []string{
		"continue-on-error: true\n        with:\n          name: ticket\n",
		`-ticket-file "$RUNNER_TEMP/ticket.json"`,
	} {
		if !strings.Contains(model, want) {
			t.Errorf("model.yml lacks %q", want)
		}
	}
	if strings.Contains(model, "inputs.ticket") {
		t.Error("model.yml still takes the ticket as an input")
	}
}

// TestRunWorkflowRebasesTheBranchBeforePushing is the regression for a branch
// pushed on a stale base: the branch is rebased onto current main before it is
// pushed, so its delta against main is only the run's own commits, and a
// conflict stops the run through a named stop reason.
func TestRunWorkflowRebasesTheBranchBeforePushing(t *testing.T) {
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	run := string(yml)
	for _, want := range []string{
		`git -c transfer.fsckObjects=true fetch --no-tags "$RUNNER_TEMP/wingman.bundle" "refs/heads/${BRANCH}:refs/heads/${BRANCH}"`,
		"git fetch --quiet --no-tags origin main",
		`git checkout -q -B "$BRANCH" "refs/heads/${BRANCH}"`,
		`git rebase "$main"`,
		"git rebase --abort",
		`echo "stop_reason=rebase-conflict" >> "$GITHUB_OUTPUT"`,
		"if: steps.rebase.outputs.stop_reason == ''",
		"if: steps.rebase.outputs.stop_reason != ''",
		"PR_STOP_REASON: ${{ needs.pr.outputs.stop_reason }}",
		`-pr-stop-reason "$PR_STOP_REASON"`,
	} {
		if !strings.Contains(run, want) {
			t.Errorf("run.yml lacks %q", want)
		}
	}
	// Order is the point, not presence: a push ahead of the rebase is the defect
	// this change exists for, and both steps would still be in the file.
	order := []string{
		`fetch --no-tags "$RUNNER_TEMP/wingman.bundle"`,
		"git fetch --quiet --no-tags origin main",
		`git rebase "$main"`,
		`git push origin "${HEAD:?}:refs/heads/${BRANCH}"`,
		"name: Stop on a conflicting rebase",
		"name: Open the PR",
	}
	prev := -1
	for _, marker := range order {
		i := strings.Index(run, marker)
		if i < 0 {
			t.Errorf("run.yml lacks %q", marker)
			continue
		}
		if i < prev {
			t.Errorf("run.yml places %q before the step it must follow", marker)
		}
		prev = i
	}
}

// TestRunWorkflowRebaseStepRunsOnAFreshRunner executes run.yml's own rebase
// script in a scratch repository with no git identity, as on a fresh runner. A
// rebase writes commits, so without the step's committer env it fails exactly
// when main has moved; a conflict must be named and anything else must fail.
func TestRunWorkflowRebaseStepRunsOnAFreshRunner(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	run := string(yml)
	step := run[strings.Index(run, "id: rebase"):]
	step = step[:strings.Index(step, "id: push")]
	envValue := func(name string) string {
		m := regexp.MustCompile(`(?m)^\s+` + name + `: (.+)$`).FindStringSubmatch(step)
		if m == nil {
			t.Fatalf("rebase step sets no %s", name)
		}
		return m[1]
	}
	committerName, committerEmail := envValue("GIT_COMMITTER_NAME"), envValue("GIT_COMMITTER_EMAIL")
	if committerName != CommitAuthorName || committerEmail != CommitAuthorEmail {
		t.Errorf("rebase committer = %s <%s>, want the run's identity %s <%s>",
			committerName, committerEmail, CommitAuthorName, CommitAuthorEmail)
	}
	start := strings.Index(step, "set -o pipefail")
	end := strings.LastIndex(step, "\n          fi\n")
	if start < 0 || end < 0 {
		t.Fatal("rebase step lacks its fetch-and-rebase block")
	}
	script := strings.ReplaceAll(step[start:end+len("\n          fi")], "\n          ", "\n")

	for _, tc := range []struct {
		name       string
		mainFile   string
		noIdentity bool
		// repaired is the repair round's bundle: none, one resolving the conflict, one
		// that also changes a file the build did not, one that does so by a rename, one
		// on a history of its own, and one git cannot read.
		repaired  string
		wantFail  bool
		wantStop  bool
		wantOnTop bool
		// wantRepair is the round's final outcome the step reports.
		wantRepair string
	}{
		{"main moved without a conflict", "other.txt", false, "", false, false, true, ""},
		{"main moved with a conflict", "run.txt", false, "", false, true, false, "failed"},
		// A failure that is not a conflict must fail the job, never read as one.
		{"a rebase that fails without a conflict", "other.txt", true, "", true, false, false, ""},
		{"a repaired bundle is pushed in place of the conflicting one", "run.txt", false, "resolved", false, false, true, "resolved"},
		{"a repaired bundle that widens the write set is not taken", "run.txt", false, "widened", false, true, false, "rejected"},
		{"a repaired bundle that renames a file the build did not touch is not taken", "run.txt", false, "renamed", false, true, false, "rejected"},
		{"a repaired bundle on a history of its own is not taken", "run.txt", false, "orphan", false, true, false, "rejected"},
		{"a repaired bundle on a main older than the build's is not taken", "run.txt", false, "stale", false, true, false, "rejected"},
		{"a repaired bundle whose commits touch a file the build did not is not taken", "run.txt", false, "intermediate", false, true, false, "rejected"},
		// main moves again after the round, so the taken bundle conflicts in turn.
		{"a repaired bundle that conflicts with a main moved since its round fails", "run.txt", false, "moved-again", false, true, false, "failed"},
		{"a repaired bundle git cannot read is not taken", "run.txt", false, "unreadable", false, true, false, "rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			git := func(cwd string, args ...string) string {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-c", "user.name=setup", "-c", "user.email=setup@example.com"}, args...)...)
				cmd.Dir = cwd
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			origin, work := filepath.Join(dir, "origin"), filepath.Join(dir, "work")
			git(dir, "init", "-q", "--bare", "-b", "main", origin)
			git(dir, "clone", "-q", origin, work)
			untouched := "a file the run never touches\n" + strings.Repeat("its line\n", 8)
			if err := os.WriteFile(filepath.Join(work, "untouched.txt"), []byte(untouched), 0o644); err != nil {
				t.Fatal(err)
			}
			git(work, "add", "untouched.txt")
			git(work, "commit", "-q", "-m", "base")
			git(work, "commit", "-q", "--allow-empty", "-m", "the main the run built on")
			git(work, "push", "-q", "origin", "HEAD:main")
			git(work, "checkout", "-q", "-b", "wingman/x-1-1")
			if err := os.WriteFile(filepath.Join(work, "run.txt"), []byte("run\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(work, "new.txt"), []byte(untouched+"its new line\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(work, "add", "run.txt", "new.txt")
			git(work, "commit", "-q", "-m", "the run's work")
			git(work, "checkout", "-q", "--detach", "main")
			// The branch reaches the step only as the build's bundle.
			temp := filepath.Join(dir, "temp")
			if err := os.MkdirAll(filepath.Join(temp, "rebase-repair"), 0o755); err != nil {
				t.Fatal(err)
			}
			git(work, "bundle", "create", "-q", filepath.Join(temp, "wingman.bundle"), "main..wingman/x-1-1")
			git(work, "branch", "-q", "-D", "wingman/x-1-1")
			// Main moves after the run was dispatched.
			other := filepath.Join(dir, "other")
			git(dir, "clone", "-q", origin, other)
			if err := os.WriteFile(filepath.Join(other, tc.mainFile), []byte("main\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(other, "add", tc.mainFile)
			git(other, "commit", "-q", "-m", "main moved")
			git(other, "push", "-q", "origin", "HEAD:main")
			repairedBundle := filepath.Join(temp, "rebase-repair", "rebase-repair.bundle")
			switch tc.repaired {
			case "":
			case "unreadable":
				if err := os.WriteFile(repairedBundle, []byte("not a bundle\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			default:
				// The round's bundle: the run's work resolved onto the main it fetched.
				switch tc.repaired {
				case "orphan":
					git(other, "checkout", "-q", "--orphan", "wingman/x-1-1")
					git(other, "rm", "-q", "-r", "--cached", ".")
				case "stale":
					git(other, "checkout", "-q", "-B", "wingman/x-1-1", "HEAD~2")
				default:
					git(other, "checkout", "-q", "-B", "wingman/x-1-1", "HEAD")
				}
				if err := os.WriteFile(filepath.Join(other, "run.txt"), []byte("main\nrun\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				files := []string{"run.txt", "new.txt"}
				if tc.repaired == "renamed" {
					// new.txt made by moving a file the build never touched, which a
					// rename-detecting diff reports as new.txt alone.
					git(other, "mv", "untouched.txt", "new.txt")
					if err := os.WriteFile(filepath.Join(other, "new.txt"), []byte(untouched+"its new line\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(filepath.Join(other, "new.txt"), []byte(untouched+"its new line\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if tc.repaired == "widened" {
					if err := os.WriteFile(filepath.Join(other, "extra.txt"), []byte("x\n"), 0o644); err != nil {
						t.Fatal(err)
					}
					files = append(files, "extra.txt")
				}
				if tc.repaired == "intermediate" {
					// A commit that changes a file outside the set and one that puts it
					// back: the net change is the build's, the pushed history is not.
					if err := os.WriteFile(filepath.Join(other, "untouched.txt"), []byte("changed\n"), 0o644); err != nil {
						t.Fatal(err)
					}
					git(other, "commit", "-q", "-am", "outside the set")
					git(other, "revert", "--no-edit", "HEAD")
				}
				git(other, append([]string{"add"}, files...)...)
				git(other, "commit", "-q", "-m", "the run's work, resolved")
				rng := "origin/main..wingman/x-1-1"
				if tc.repaired == "orphan" {
					rng = "wingman/x-1-1"
				}
				git(other, "bundle", "create", "-q", repairedBundle, rng)
				if tc.repaired == "moved-again" {
					git(other, "checkout", "-q", "--detach", "origin/main")
					if err := os.WriteFile(filepath.Join(other, "run.txt"), []byte("main again\n"), 0o644); err != nil {
						t.Fatal(err)
					}
					git(other, "commit", "-q", "-am", "main moved again")
					git(other, "push", "-q", "origin", "HEAD:main")
				}
			}

			output := filepath.Join(dir, "github_output")
			cmd := exec.Command("bash", "-e", "-c", script)
			cmd.Dir = work
			// user.useConfigOnly stops git inventing an identity from the hostname, as
			// macOS does, so a missing committer fails here as it does on the runner.
			cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
				"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=user.useConfigOnly", "GIT_CONFIG_VALUE_0=true",
				"BRANCH=wingman/x-1-1", "GITHUB_OUTPUT="+output, "RUNNER_TEMP="+temp)
			if tc.repaired != "" || tc.wantStop {
				// pr-meta's trial found the conflict a round was started for.
				cmd.Env = append(cmd.Env, "CONFLICT=true")
			}
			if !tc.noIdentity {
				cmd.Env = append(cmd.Env, "GIT_COMMITTER_NAME="+committerName, "GIT_COMMITTER_EMAIL="+committerEmail)
			}
			if out, err := cmd.CombinedOutput(); (err != nil) != tc.wantFail {
				t.Fatalf("rebase step error = %v, want failure %v\n%s", err, tc.wantFail, out)
			}
			written, _ := os.ReadFile(output)
			if got := strings.Contains(string(written), "stop_reason=rebase-conflict"); got != tc.wantStop {
				t.Errorf("stop_reason written = %v, want %v (output %q)", got, tc.wantStop, written)
			}
			if !tc.wantFail && !strings.Contains(string(written), "rebase_repair="+tc.wantRepair+"\n") {
				t.Errorf("outputs = %q, want rebase_repair=%s", written, tc.wantRepair)
			}
			wantBase := ""
			if tc.wantRepair == "resolved" {
				wantBase = git(work, "rev-parse", "origin/main")
			}
			if got := strings.Contains(string(written), "repair_base="+wantBase+"\n"); !tc.wantStop && !tc.wantFail && !got {
				t.Errorf("outputs = %q, want repair_base=%s", written, wantBase)
			}
			onTop := git(work, "rev-parse", "wingman/x-1-1~1") == git(work, "rev-parse", "origin/main")
			if onTop != tc.wantOnTop {
				t.Errorf("branch rebased onto main = %v, want %v", onTop, tc.wantOnTop)
			}
		})
	}
}

func TestBranchNameMatchesThePRJobsPattern(t *testing.T) {
	pattern := regexp.MustCompile(strings.ReplaceAll(branchPattern, "${GITHUB_RUN_ID}", "42"))
	for _, id := range []string{"ABC-12", "xyz-7", "A1-2-3", "x"} {
		tk := testTicket
		tk.ID = id
		if err := tk.Validate(); err != nil {
			t.Fatalf("%q: %v", id, err)
		}
		if got := BranchName(tk.BranchSegment(), "42-3"); !pattern.MatchString(got) {
			t.Errorf("branch %q does not match the pr job's pattern", got)
		}
	}
	for _, branch := range []string{"wingman/ABC-12-42-3", "wingman/abc--12-42-3", "wingman/abc-12-43-3", "wingman/-42-3"} {
		if pattern.MatchString(branch) {
			t.Errorf("pattern accepts %q", branch)
		}
	}
}

func TestBuildRefusesAMismatchedIdentityBeforeTheAgent(t *testing.T) {
	for name, id := range map[string]Identity{
		"no account":          {Owner: "octo"},
		"another account":     {Account: "work-account", Owner: "octo"},
		"a GitHub token held": {Account: "octo", Owner: "octo", GitHubToken: true},
	} {
		t.Run(name, func(t *testing.T) {
			agent := &fakeAgent{}
			deps, completions, reported := testDeps(validObjects(), agent)
			c := testConfig(t, initRepo(t))
			c.Identity = id

			res, err := Build(context.Background(), deps, c)
			if !errors.Is(err, ErrIdentityMismatch) || res.Changed {
				t.Fatalf("err = %v, result %+v", err, res)
			}
			if agent.calls != 0 || len(completions) != 0 {
				t.Fatalf("agent ran %d times, completions %v", agent.calls, completions)
			}
			if sum := reported.last(t); sum.Outcome != OutcomeStopped || sum.StopReason != StopIdentityMismatch {
				t.Fatalf("summary = %s/%s", sum.Outcome, sum.StopReason)
			}
		})
	}
}

func TestBuildChecksTheIdentityBeforeTheTicket(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), &fakeAgent{})
	c := testConfig(t, initRepo(t))
	c.Identity = Identity{Account: "octo", Owner: "octo", GitHubToken: true}
	c.Ticket = Ticket{}
	if _, err := Build(context.Background(), deps, c); !errors.Is(err, ErrIdentityMismatch) {
		t.Fatalf("err = %v, want ErrIdentityMismatch", err)
	}
	if sum := reported.last(t); sum.StopReason != StopIdentityMismatch {
		t.Fatalf("stop reason = %s", sum.StopReason)
	}
}

func TestBuildStopsOnAnUnbuildableTicketBeforeTheAgent(t *testing.T) {
	for name, tk := range map[string]Ticket{
		"no ticket":         {},
		"no body":           {ID: "ABC-12", Title: "t", Size: "S"},
		"an unsafe id":      {ID: "../x", Title: "t", Size: "S", Body: "b"},
		"a multiline title": {ID: "ABC-12", Title: "t\nu", Size: "S", Body: "b"},
	} {
		t.Run(name, func(t *testing.T) {
			agent := &fakeAgent{}
			deps, _, reported := testDeps(validObjects(), agent)
			c := testConfig(t, initRepo(t))
			c.Ticket = tk

			if _, err := Build(context.Background(), deps, c); !errors.Is(err, ErrTicketInvalid) {
				t.Fatalf("err = %v, want ErrTicketInvalid", err)
			}
			if agent.calls != 0 {
				t.Fatalf("agent ran %d times", agent.calls)
			}
			if sum := reported.last(t); sum.Outcome != OutcomeStopped || sum.StopReason != StopTicketMissing {
				t.Fatalf("summary = %s/%s", sum.Outcome, sum.StopReason)
			}
		})
	}
}

func TestBuildDependsOnNoRecordStore(t *testing.T) {
	store := reflect.TypeFor[RecordStore]()
	deps := reflect.TypeFor[BuildDeps]()
	for f := range deps.Fields() {
		if f.Type.Implements(store) {
			t.Errorf("BuildDeps.%s can write run records", f.Name)
		}
	}
}

func TestBuildReportsASummaryTheRecordJobAccepts(t *testing.T) {
	agent := &fakeAgent{
		edit: func(dir string) error {
			return os.WriteFile(filepath.Join(dir, "version.go"), []byte("package x\n"), 0o600)
		},
		events: `{"type":"step_finish","part":{"tokens":{"input":10,"output":2},"cost":0.5}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	raw, err := reported.last(t).Encode()
	if err != nil {
		t.Fatal(err)
	}
	if strings.ContainsAny(raw, "\r\n") {
		t.Fatalf("summary spans lines: %q", raw)
	}
	got, err := ParseSummary(raw, c.AttemptID, c.Ticket, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got.Outcome != OutcomeBuilt || got.Branch != BranchName(c.Ticket.BranchSegment(), c.AttemptID) ||
		len(got.Steps) != 2 || got.Steps[0].Tokens.Cost != 0.5 {
		t.Fatalf("summary = %+v", got)
	}
}

func TestBuildFailsWhenTheSummaryCannotBeReported(t *testing.T) {
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	deps.Report = func(Summary) error { return errors.New("GITHUB_OUTPUT unwritable") }
	_, err := Build(context.Background(), deps, testConfig(t, initRepo(t)))
	if !errors.Is(err, ErrSummaryUnreported) {
		t.Fatalf("err = %v, want it marked unreported", err)
	}

	deps, _, _ = testDeps(fakeObjects{}, &fakeAgent{})
	deps.Report = func(Summary) error { return errors.New("GITHUB_OUTPUT unwritable") }
	_, err = Build(context.Background(), deps, testConfig(t, initRepo(t)))
	var stopped *StopError
	if !errors.As(err, &stopped) || !errors.Is(err, ErrSummaryUnreported) {
		t.Fatalf("err = %v, want a stop marked unreported", err)
	}
}

// TestRunAgentLogsEveryModelRequest asserts one modelRequest line per
// step_finish event, carrying that request's own tokens.
func TestRunAgentLogsEveryModelRequest(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n"), events: strings.Join([]string{
		`{"type":"step_finish","part":{"tokens":{"input":14946,"output":104,"cache":{"read":5248}}}}`,
		`{"type":"text","part":{"text":"reading"}}`,
		`{"type":"step_finish","part":{"tokens":{"input":15210,"output":96,"cache":{"read":14848}}}}`,
	}, "\n") + "\n"}
	deps, _, _ := testDeps(validObjects(), agent)
	var logs bytes.Buffer
	deps.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	type request struct {
		Phase     string `json:"phase"`
		Round     int    `json:"round"`
		Request   int    `json:"request"`
		Input     int64  `json:"input"`
		CacheRead int64  `json:"cacheRead"`
		Output    int64  `json:"output"`
	}
	var got []request
	for _, line := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var l struct {
			Msg string `json:"msg"`
			request
		}
		if err := json.Unmarshal([]byte(line), &l); err != nil {
			t.Fatal(err)
		}
		if l.Msg == "modelRequest" && l.Phase == string(PhaseBuild) {
			got = append(got, l.request)
		}
	}
	want := []request{
		{string(PhaseBuild), 1, 1, 14946, 5248, 104},
		{string(PhaseBuild), 1, 2, 15210, 14848, 96},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("modelRequest lines = %+v, want %+v", got, want)
	}
}

// commitBlock is a valid commit-message block for testTicket naming subject.
func commitBlock(subject string) string {
	return "Done.\n\n```commit-message\n" + subject + "\n\nAdds the version file.\n\n- add version.go\n```"
}

func TestBuildCommitsWithTheAgentsCommitMessage(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n"), events: planEvent(commitBlock("feat(x): ABC-12 add the version file"))}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	c.Ticket.Title = "[BE] Add a file"

	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustGit(t, c.Repo, "log", "-1", "--format=%B", res.Branch); got != "feat(x): ABC-12 add the version file\n\n- add version.go\n\n" {
		t.Fatalf("commit message = %q", got)
	}
	sum := reported.last(t)
	if sum.CommitSubject != "feat(x): ABC-12 add the version file" || sum.CommitBody != "- add version.go" ||
		sum.PRSummary != "Adds the version file." {
		t.Fatalf("summary commit fields = %q, %q, %q", sum.CommitSubject, sum.CommitBody, sum.PRSummary)
	}
}

func TestBuildFallsBackToTheLaneAndPackageWithoutAValidBlock(t *testing.T) {
	agent := &fakeAgent{
		edit: func(dir string) error {
			if err := os.MkdirAll(filepath.Join(dir, "internal", "runner"), 0o700); err != nil {
				return err
			}
			return edit("internal/runner/x.go", "package runner\n")(dir)
		},
		events: planEvent(commitBlock("feat: add it")),
	}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	c.Ticket.Title = "[INFRA] Add a file"

	res, err := Build(context.Background(), deps, c)
	if err != nil {
		t.Fatal(err)
	}
	if got := mustGit(t, c.Repo, "log", "-1", "--format=%B", res.Branch); got != "chore(runner): ABC-12 add a file\n\nAdd a file.\n\n" {
		t.Fatalf("commit message = %q", got)
	}
	sum := reported.last(t)
	if sum.CommitSubject != "chore(runner): ABC-12 add a file" || sum.CommitBody != c.Ticket.Body || sum.PRSummary != "Add a file" {
		t.Fatalf("summary commit fields = %q, %q, %q", sum.CommitSubject, sum.CommitBody, sum.PRSummary)
	}
}

func TestBuildKeepsAValidCommitMessageOverALaterInvalidOne(t *testing.T) {
	agent := &fakeAgent{
		edit: edit("version.go", "package x\n"),
		eventsFn: func(call int) string {
			if call == 1 {
				return planEvent(commitBlock("feat(x): ABC-12 add the version file"))
			}
			return planEvent(commitBlock("bound the retries"))
		},
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{events: reviewEvent("the retry never bounds its attempts")}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if sum := reported.last(t); sum.CommitSubject != "feat(x): ABC-12 add the version file" {
		t.Fatalf("commit subject = %q, want the build round's valid one", sum.CommitSubject)
	}
}

func TestBuildFallbackScopesFilesTheAgentCommittedItself(t *testing.T) {
	agent := &fakeAgent{
		edit: func(dir string) error {
			if err := os.MkdirAll(filepath.Join(dir, "internal", "dispatcher"), 0o700); err != nil {
				return err
			}
			if err := edit("internal/dispatcher/x.go", "package dispatcher\n")(dir); err != nil {
				return err
			}
			cmd := exec.Command("git", "-c", "user.name=a", "-c", "user.email=a@a", "commit", "-qam", "wip")
			cmd.Dir = dir
			if out, err := exec.Command("git", "-C", dir, "add", "-A").CombinedOutput(); err != nil {
				return fmt.Errorf("git add: %v: %s", err, out)
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("git commit: %v: %s", err, out)
			}
			return nil
		},
		events: planEvent("Done."),
	}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	c.Ticket.Title = "[BE] Add a file"

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if sum := reported.last(t); sum.CommitSubject != "feat(dispatcher): ABC-12 add a file" {
		t.Fatalf("commit subject = %q, want the scope of the file the agent committed", sum.CommitSubject)
	}
}

func TestBuildCommitsWithTheFixRoundsCommitMessage(t *testing.T) {
	agent := &fakeAgent{
		edit: edit("version.go", "package x\n"),
		eventsFn: func(call int) string {
			if call == 1 {
				return planEvent(commitBlock("feat(x): ABC-12 add the version file"))
			}
			return planEvent(commitBlock("fix(x): ABC-12 bound the retries"))
		},
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{events: reviewEvent("the retry never bounds its attempts")}
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(agent.prompts[1], commitMessageInstruction) {
		t.Fatalf("fix round prompt = %q, want it to end with the commit-message instruction", agent.prompts[1])
	}
	if sum := reported.last(t); sum.CommitSubject != "fix(x): ABC-12 bound the retries" {
		t.Fatalf("commit subject = %q, want the fix round's", sum.CommitSubject)
	}
}

func TestDetailPartsDropsEmptyParts(t *testing.T) {
	for _, tt := range []struct {
		parts []string
		want  string
	}{
		{[]string{"review findings open: x", ""}, "review findings open: x"},
		{[]string{"", "checks: vet failing"}, "checks: vet failing"},
		{[]string{"a", "b"}, "a; b"},
	} {
		if got := detailParts(tt.parts...); got != tt.want {
			t.Errorf("detailParts(%q) = %q, want %q", tt.parts, got, tt.want)
		}
	}
}

// readsOnlyEvents is one agent invocation's stream that only reads: n model
// requests, each carrying a read of one file and no edit or write. The last
// request reads the largest context, so the invocation's peak context is
// unambiguous.
func readsOnlyEvents(n int) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, `{"type":"step_finish","part":{"tokens":{"input":%d,"cache":{"read":%d}},`+
			`"tools":[{"tool":"read","path":"pkg/file-%d.go"}]}}`+"\n", i+1, i+1, i)
	}
	return b.String()
}

// TestBuildStopsWhenTheAgentMakesNoProgress covers a build phase that only
// reads: it stops at the limit rather than at the wall clock, and its summary
// names what the agent did on the way. With nothing edited, nothing is
// committed.
func TestBuildStopsWhenTheAgentMakesNoProgress(t *testing.T) {
	agent := &fakeAgent{events: readsOnlyEvents(DEFAULT_NO_PROGRESS_STEPS)}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))

	_, err := Build(context.Background(), deps, c)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Outcome != OutcomeAgentFailed || stop.Reason != StopAgentNoProgress {
		t.Fatalf("err = %v, want the no-progress stop", err)
	}
	sum := reported.last(t)
	if sum.Phase != PhaseBuild {
		t.Fatalf("phase = %s, want the build phase", sum.Phase)
	}
	want := fmt.Sprintf("no file change in %d steps (peak context %d tokens)",
		DEFAULT_NO_PROGRESS_STEPS, 2*DEFAULT_NO_PROGRESS_STEPS)
	if sum.StopDetail != want {
		t.Fatalf("stop detail = %q, want %q", sum.StopDetail, want)
	}
	if len(sum.ReadFiles) != DEFAULT_NO_PROGRESS_STEPS || sum.ReadFiles[0] != "pkg/file-0.go" {
		t.Fatalf("files read = %q, want the %d files the agent read", sum.ReadFiles, DEFAULT_NO_PROGRESS_STEPS)
	}
	if sum.PeakContextTokens != 2*DEFAULT_NO_PROGRESS_STEPS {
		t.Fatalf("peak context = %d, want the largest request's own context", sum.PeakContextTokens)
	}
	if len(agent.prompts) != 1 {
		t.Fatalf("the build agent ran %d times, want the one round it stalled in", len(agent.prompts))
	}
	if _, ok := sum.DurationsMS[string(PhaseCommit)]; ok || sum.CommitSubject != "" {
		t.Fatalf("durations %v, subject %q, want no commit for a stop that edited nothing", sum.DurationsMS, sum.CommitSubject)
	}
}

// TestBuildDoesNotStopWhenTheAgentEdits covers a run that edits within the
// limit: every read stretch sits under it, so the run is exactly the run it was
// before the guard.
func TestBuildDoesNotStopWhenTheAgentEdits(t *testing.T) {
	reads := readsOnlyEvents(DEFAULT_NO_PROGRESS_STEPS - 1)
	writeStep := `{"type":"step_finish","part":{"tokens":{"input":1},"tools":[{"tool":"write","path":"version.go"}]}}` + "\n"
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: reads + writeStep + reads,
	}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if sum := reported.last(t); sum.Outcome != OutcomeBuilt || sum.StopReason != "" {
		t.Fatalf("summary = %s/%s, want the ordinary built run", sum.Outcome, sum.StopReason)
	}
}

// stallingAgent reads past the limit, then runs until the runner cancels it.
type stallingAgent struct{}

func (stallingAgent) Run(ctx context.Context, _, _, _, _ string, stdout, _ io.Writer) error {
	if _, err := io.WriteString(stdout, readsOnlyEvents(DEFAULT_NO_PROGRESS_STEPS)); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

// TestBuildCancelsAStalledAgentWhileItRuns asserts the guard stops an agent that would run to its deadline.
func TestBuildCancelsAStalledAgentWhileItRuns(t *testing.T) {
	deps, completions, reported := testDeps(validObjects(), nil)
	deps.Agent = stallingAgent{}
	c := testConfig(t, initRepo(t))
	c.AgentTimeout = 30 * time.Second

	begun := time.Now()
	_, err := Build(context.Background(), deps, c)
	if took := time.Since(begun); took > 10*time.Second {
		t.Fatalf("Build took %s, want the guard to stop the agent long before its deadline", took)
	}
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopAgentNoProgress {
		t.Fatalf("err = %v, want the no-progress stop", err)
	}
	rec := reported.last(t)
	if _, ok := completions[rec.Steps[0].CompletionsObject]; !ok {
		t.Fatal("completions were not uploaded after the guard's stop")
	}
}

// editingBlockingAgent edits version.go, then runs until its deadline.
type editingBlockingAgent struct{}

func (editingBlockingAgent) Run(ctx context.Context, dir, _, _, _ string, stdout, _ io.Writer) error {
	if err := edit("version.go", "package x\n")(dir); err != nil {
		return err
	}
	if _, err := io.WriteString(stdout, "{}\n"); err != nil {
		return err
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestBuildCommitsTheEditsOfAStoppedBuildAsADraftKeepingTheStop(t *testing.T) {
	tests := []struct {
		name        string
		prepare     func(*BuildDeps, *BuildConfig)
		wantOutcome Outcome
		wantReason  StopReason
		wantDetail  string
	}{
		{"agent-no-progress", func(d *BuildDeps, _ *BuildConfig) {
			d.Agent = &fakeAgent{edit: edit("version.go", "package x\n"), events: readsOnlyEvents(DEFAULT_NO_PROGRESS_STEPS)}
		}, OutcomeAgentFailed, StopAgentNoProgress, "no file change in"},
		{"agent-timeout", func(d *BuildDeps, c *BuildConfig) {
			d.Agent = editingBlockingAgent{}
			c.AgentTimeout = 100 * time.Millisecond
		}, OutcomeAgentFailed, StopAgentTimeout, "agent exceeded"},
		{"run-budget", func(d *BuildDeps, c *BuildConfig) {
			// The plan agent leaves an edit and spends the build stage's budget,
			// so the build stops before its first round with the edit pending.
			started := time.Now()
			clock := started
			d.Now = func() time.Time { return clock }
			d.PlanAgent = &fakeAgent{events: planEvent("```plan-files\nversion.go\n```"), edit: func(dir string) error {
				clock = started.Add(nfr1BuildBudget + time.Minute)
				return edit("version.go", "package x\n")(dir)
			}}
			d.Projections.(fakeObjects)["projections/"+testSHA+"/"+planProjectionFile] = []byte("# Plan rules\n\n" + ticketSentinel)
			c.Ticket.Size = "M"
		}, OutcomeStopped, StopRunBudget, "budget was spent"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deps, _, reported := testDeps(validObjects(), &fakeAgent{})
			c := testConfig(t, initRepo(t))
			tt.prepare(&deps, &c)

			res, err := Build(context.Background(), deps, c)
			if err != nil {
				t.Fatal(err)
			}
			if !res.Changed || res.Branch != "wingman/abc-12-42-1" {
				t.Fatalf("result = %+v, want the branch bundled", res)
			}
			if _, err := os.Stat(res.BundlePath); err != nil {
				t.Fatalf("bundle: %v", err)
			}
			sum := reported.last(t)
			if sum.Outcome != tt.wantOutcome || sum.StopReason != tt.wantReason || sum.Phase != PhaseBuild {
				t.Fatalf("summary = %s/%s at %s, want %s/%s at the build phase",
					sum.Outcome, sum.StopReason, sum.Phase, tt.wantOutcome, tt.wantReason)
			}
			if sum.Ready || !strings.Contains(sum.StopDetail, tt.wantDetail) {
				t.Fatalf("ready %v, detail %q, want a draft naming the stop", sum.Ready, sum.StopDetail)
			}
			if !slices.Equal(sum.EditedFiles, []string{"version.go"}) || sum.DiffLines.Added == 0 {
				t.Fatalf("edited %q, diff %+v, want the pending edit committed", sum.EditedFiles, sum.DiffLines)
			}
			if _, ok := sum.DurationsMS[string(PhaseCommit)]; !ok {
				t.Fatalf("durations = %v, want the commit timed", sum.DurationsMS)
			}
			if !strings.Contains(res.LoopDetail, string(tt.wantReason)) || sum.LoopDetail != res.LoopDetail {
				t.Fatalf("loop detail %q, summary %q, want the draft to name the stop", res.LoopDetail, sum.LoopDetail)
			}
		})
	}
}

func TestBuildStopsOnAWorkflowOnlyKeptBuild(t *testing.T) {
	agent := &fakeAgent{edit: func(dir string) error {
		if err := os.MkdirAll(filepath.Join(dir, ".github", "workflows"), 0o700); err != nil {
			return err
		}
		return edit(".github/workflows/ci.yml", "on: push\n")(dir)
	}, events: readsOnlyEvents(DEFAULT_NO_PROGRESS_STEPS)}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))

	res, err := Build(context.Background(), deps, c)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopWorkflowChange {
		t.Fatalf("err = %v, want a workflow-change stop", err)
	}
	if res.Changed || res.BundlePath != "" {
		t.Fatalf("result = %+v, want nothing bundled", res)
	}
	sum := reported.last(t)
	if sum.StopReason != StopWorkflowChange || sum.Phase != PhaseCommit || sum.Ready {
		t.Fatalf("summary = %s at %s, ready %v, want workflow-change at the commit", sum.StopReason, sum.Phase, sum.Ready)
	}
}

func TestBuildCommitsNothingForAnotherStopWithPendingEdits(t *testing.T) {
	agent := &fakeAgent{edit: edit("version.go", "package x\n"), err: errors.New("exit status 1")}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))

	res, err := Build(context.Background(), deps, c)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopAgentExit || res.Changed {
		t.Fatalf("err = %v, changed %v, want the agent-exit stop and nothing bundled", err, res.Changed)
	}
	if sum := reported.last(t); len(sum.EditedFiles) != 0 {
		t.Fatalf("edited = %q, want nothing committed", sum.EditedFiles)
	}
	if _, err := os.Stat(filepath.Join(c.TempDir, bundleName)); err == nil {
		t.Fatal("a bundle was written")
	}
}

func TestBuildRefusesToBundleASecretInAStoppedBuildsEdits(t *testing.T) {
	const secret = "sk-live-abcdef"
	agent := &fakeAgent{edit: edit("cfg.go", `var k = "`+secret+`"`), events: readsOnlyEvents(DEFAULT_NO_PROGRESS_STEPS)}
	deps, _, reported := testDeps(validObjects(), agent)
	c := testConfig(t, initRepo(t))
	c.Secrets = []string{secret}

	res, err := Build(context.Background(), deps, c)
	if err == nil || res.Changed {
		t.Fatal("Build bundled a stopped branch holding the secret")
	}
	sum := reported.last(t)
	if sum.StopReason != StopSecretInBranch || sum.Phase != PhaseCommit || strings.Contains(sum.StopDetail, secret) {
		t.Fatalf("summary = %s at %s, detail %q, want the secret stop at commit", sum.StopReason, sum.Phase, sum.StopDetail)
	}
	if _, err := os.Stat(filepath.Join(c.TempDir, bundleName)); err == nil {
		t.Fatal("a bundle was written")
	}
}

// TestBuildClassifiesARealFailureBeforeNoProgress asserts a stalled stream that
// also ended in a failure reports the failure, with its stderr tail logged.
func TestBuildClassifiesARealFailureBeforeNoProgress(t *testing.T) {
	agent := exitClassifiedAgent{&fakeAgent{events: readsOnlyEvents(DEFAULT_NO_PROGRESS_STEPS), stderr: "model unreachable", err: exitWith(t, 7)}}
	deps, _, reported := testDeps(validObjects(), nil)
	deps.Agent = agent
	var logs strings.Builder
	deps.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	c := testConfig(t, initRepo(t))

	_, err := Build(context.Background(), deps, c)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Outcome != OutcomeInfraFailure || stop.Reason != StopModelUnavailable {
		t.Fatalf("err = %v, want the classified failure, not no-progress", err)
	}
	if got := reported.last(t).StopReason; got != StopModelUnavailable {
		t.Fatalf("reason = %s", got)
	}
	if !strings.Contains(logs.String(), "agentFailed") || !strings.Contains(logs.String(), "model unreachable") {
		t.Fatalf("logs = %s, want the failure and its stderr tail", logs.String())
	}
}

// ignoringAgent stalls, then ignores the guard's cancel and outlives its deadline.
type ignoringAgent struct{}

func (ignoringAgent) Run(_ context.Context, _, _, _, _ string, stdout, _ io.Writer) error {
	if _, err := io.WriteString(stdout, readsOnlyEvents(DEFAULT_NO_PROGRESS_STEPS)); err != nil {
		return err
	}
	time.Sleep(300 * time.Millisecond)
	return nil
}

// TestBuildReportsATimeoutOverNoProgress asserts a stalled agent that also ran out its deadline is a timeout.
func TestBuildReportsATimeoutOverNoProgress(t *testing.T) {
	deps, _, reported := testDeps(validObjects(), nil)
	deps.Agent = ignoringAgent{}
	c := testConfig(t, initRepo(t))
	c.AgentTimeout = 100 * time.Millisecond

	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build succeeded")
	}
	if got := reported.last(t).StopReason; got != StopAgentTimeout {
		t.Fatalf("reason = %s, want the timeout", got)
	}
}

func TestEndedByOurStop(t *testing.T) {
	signalled := exec.Command("sh", "-c", "kill -9 $$").Run()
	for _, tt := range []struct {
		name      string
		err       error
		want      bool
		delivered bool
	}{
		{"cancelled context", fmt.Errorf("run: %w", context.Canceled), true, true},
		{"killed process", signalled, true, true},
		{"killed process with no cancel delivered", signalled, false, false},
		{"cancelled context with no cancel delivered", context.Canceled, false, false},
		{"ordinary exit", exitWith(t, 1), false, true},
		{"other error", errors.New("boom"), false, true},
	} {
		if got := endedByOurStop(tt.err, tt.delivered); got != tt.want {
			t.Errorf("%s: endedByOurStop = %v, want %v", tt.name, got, tt.want)
		}
	}
}

// TestBuildCountsNoProgressPerRound pins that the count is per invocation by
// construction: every round one step under the limit passes, and a fix round at
// the limit stops.
func TestBuildCountsNoProgressPerRound(t *testing.T) {
	underLimit := readsOnlyEvents(DEFAULT_NO_PROGRESS_STEPS - 1)
	run := func(t *testing.T, laterRounds string) (*fakeAgent, BuildResult) {
		agent := &fakeAgent{edit: edit("version.go", "package x\n"), eventsFn: func(call int) string {
			if call == 1 {
				return underLimit
			}
			return laterRounds
		}}
		deps, _, _ := testDeps(validObjects(), agent)
		deps.ReviewAgent = &fakeAgent{events: reviewEvent("the ticket also asks for a second file")}
		res, err := Build(context.Background(), deps, testConfig(t, initRepo(t)))
		if err != nil {
			t.Fatal(err)
		}
		return agent, res
	}

	agent, res := run(t, underLimit)
	// The build round and both fix rounds each stay under the limit.
	if len(agent.prompts) != 3 || strings.Contains(res.LoopDetail, "no file change") {
		t.Fatalf("rounds = %d, loop detail = %q, want every round to pass the guard", len(agent.prompts), res.LoopDetail)
	}
	// A fix round's stop surfaces as the review failure the run opens as a draft with.
	_, res = run(t, readsOnlyEvents(DEFAULT_NO_PROGRESS_STEPS))
	if !strings.Contains(res.LoopDetail, "no file change in") {
		t.Fatalf("loop detail = %q, want the fix round stopped for no progress", res.LoopDetail)
	}
}

// TestBuildDoesNotGuardThePlanPhase covers the plan pass: it never edits, so a
// plan that reads its way through the repository is doing its job.
func TestBuildDoesNotGuardThePlanPhase(t *testing.T) {
	planAgent := &fakeAgent{events: readsOnlyEvents(2*DEFAULT_NO_PROGRESS_STEPS) +
		planEvent("```plan-files\nversion.go\n```")}
	buildAgent := &fakeAgent{edit: edit("version.go", "package x\n")}
	objects := validObjects()
	objects["projections/"+testSHA+"/"+planProjectionFile] = []byte("# Plan rules\n\n" + ticketSentinel)
	deps, _, reported := testDeps(objects, buildAgent)
	deps.PlanAgent = planAgent
	c := testConfig(t, initRepo(t))
	c.Ticket.Size = "M"

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	sum := reported.last(t)
	if sum.Outcome != OutcomeBuilt {
		t.Fatalf("summary = %s/%s, want the plan phase exempt so the build proceeds", sum.Outcome, sum.StopReason)
	}
	if len(sum.ReadFiles) != 2*DEFAULT_NO_PROGRESS_STEPS {
		t.Fatalf("files read = %d, want the plan agent's own reads in the run's summary", len(sum.ReadFiles))
	}
}

func TestPrePRLoopStopsWhenTheChangedPathsCannotBeListed(t *testing.T) {
	agent := &fakeAgent{edit: func(dir string) error {
		// An unborn HEAD leaves status working and breaks the diff against the base.
		mustGit(t, dir, "symbolic-ref", "HEAD", "refs/heads/unborn")
		return edit("version.go", "package x\n")(dir)
	}}
	deps, _, reported := testDeps(validObjects(), agent)
	checked := false
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checked = true
		return "", "", nil
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err == nil {
		t.Fatal("Build = nil, want the stop")
	}
	if checked {
		t.Fatal("the checks ran without the changed paths, which would skip the web steps")
	}
	if rec := reported.last(t); rec.Outcome != OutcomeInfraFailure || rec.StopReason != StopChecksRun {
		t.Fatalf("record = %s/%s, want infra-failure/%s", rec.Outcome, rec.StopReason, StopChecksRun)
	}
}

// TestPrePRLoopCarriesTheRepairRoundsSessionAndCommitMessageForward covers what
// a repair round hands on: its prompt asks for the commit message, a valid block
// from it is the run's message, and the next fix round resumes the session it
// reported.
func TestPrePRLoopCarriesTheRepairRoundsSessionAndCommitMessageForward(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	agent := &fakeAgent{
		edit: edit("version.go", "package x\n"),
		eventsFn: func(call int) string {
			if call == 3 {
				return `{"type":"step_finish","sessionID":"ses_repair","part":{"tokens":{}}}` + "\n" +
					planEvent(commitBlock("fix(x): ABC-12 repair the build"))
			}
			return `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n"
		},
	}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.ReviewAgent = &fakeAgent{eventsFn: func(call int) string {
		if call < 3 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}}
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		if agent.calls == 2 {
			return checkVet, "vet failed: bad format", nil
		}
		return "", "", nil
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	if agent.calls != 4 {
		t.Fatalf("build agent ran %d times, want the build, two fix rounds and one repair round", agent.calls)
	}
	if !strings.HasSuffix(agent.prompts[2], commitMessageInstruction) {
		t.Fatalf("repair round prompt = %q, want it to end with the commit-message instruction", agent.prompts[2])
	}
	if agent.sessions[3] != "ses_repair" {
		t.Fatalf("second fix round session = %q, want the repair round's ses_repair", agent.sessions[3])
	}
	if sum := reported.last(t); sum.CommitSubject != "fix(x): ABC-12 repair the build" {
		t.Fatalf("commit subject = %q, want the repair round's", sum.CommitSubject)
	}
}

// TestPrePRLoopNamesTheFixRoundThatFixedAFindingNotTheRepairRound covers the
// review table after a repair: the finding was fixed by the fix round, which
// ran as round 2, and the repair round that followed it ran as round 3.
func TestPrePRLoopNamesTheFixRoundThatFixedAFindingNotTheRepairRound(t *testing.T) {
	rec, _, _, _ := repairRun(t, checkVet, time.Minute)

	want := []ReviewFinding{{Finding: "the retry never bounds its attempts", Resolution: "fixed in round 2", Source: "p/r"}}
	if !slices.Equal(rec.ReviewFindings, want) {
		t.Fatalf("review findings = %+v, want %+v", rec.ReviewFindings, want)
	}
}

// loadSafeAgentTimeout is the agent timeout for a test in which some call must
// finish inside it on a loaded runner, so it is seconds, not milliseconds; a
// test that waits it out runs in parallel to hide the wait.
const loadSafeAgentTimeout = 2 * time.Second

// timingOutAgent runs the build agent normally except for its call-th call,
// which moves the clock to at after the run's start and then outlives its
// deadline.
type timingOutAgent struct {
	agent   *fakeAgent
	clock   *time.Time
	started time.Time
	at      time.Duration
	call    int
}

func (a timingOutAgent) Run(ctx context.Context, dir, session, prompt, rules string, stdout, stderr io.Writer) error {
	if a.agent.calls+1 != a.call {
		return a.agent.Run(ctx, dir, session, prompt, rules, stdout, stderr)
	}
	*a.clock = a.started.Add(a.at)
	<-ctx.Done()
	return ctx.Err()
}

// TestPrePRLoopJudgesARepairRoundsTimeoutByTheRunCap covers the repair round's
// timeout label: the round is paid from the run cap, so a timeout is the cap
// spent — the run out of time with its gate failing, opened for the owner —
// only when the clock is past the round's deadline against it, however long ago
// the review stage's own budget ran out; before that it is the agent's own
// timeout, which drafts the PR naming it.
func TestPrePRLoopJudgesARepairRoundsTimeoutByTheRunCap(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name       string
		at         time.Duration
		want       string
		needsOwner bool
	}{
		{"cap left", nfr1RunCap - commitStepsFloor - repairCheckRoom - time.Minute, "(" + string(StopAgentTimeout) + ")", false},
		{"cap spent", nfr1RunCap - commitStepsFloor, "fix round 1's edits not checked or re-reviewed (run time spent); " +
			"findings addressed by a fix round, not re-reviewed: the retry never bounds its attempts; " +
			"checks: vet failing after 1 fix round (run time spent)", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			agent := &fakeAgent{
				edit:   edit("version.go", "package x\n"),
				events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
			}
			deps, _, reported := testDeps(validObjects(), agent)
			started := time.Now()
			clock := started
			deps.Now = func() time.Time { return clock }
			deps.Agent = timingOutAgent{agent: agent, clock: &clock, started: started, at: tt.at, call: 3}
			deps.ReviewAgent = &fakeAgent{events: reviewEvent("the retry never bounds its attempts")}
			checks := 0
			deps.Checks = func(context.Context, string, []string) (string, string, error) {
				checks++
				if checks == 2 {
					clock = started.Add(time.Minute)
					return checkVet, "vet failed: bad format", nil
				}
				return "", "", nil
			}
			c := testConfig(t, initRepo(t))
			c.AgentTimeout = loadSafeAgentTimeout

			if _, err := Build(context.Background(), deps, c); err != nil {
				t.Fatal(err)
			}
			if rec := reported.last(t); rec.Ready || rec.NeedsOwner != tt.needsOwner || !strings.Contains(rec.LoopDetail, tt.want) {
				t.Fatalf("ready = %v, needs owner = %v, detail = %q, want needs owner %v and %q",
					rec.Ready, rec.NeedsOwner, rec.LoopDetail, tt.needsOwner, tt.want)
			}
		})
	}
}

// gateRoundsRun drives a one-finding run through the pre-open loop on a fixed
// clock, with checks answering in turn from gates — the build round's first, a
// missing entry passing — and reviews answering by call. agent wraps the build
// agent, so a test can script a round that spends the clock.
func gateRoundsRun(t *testing.T, gates []string, reviews func(call int, clock *time.Time, started time.Time) string,
	agent func(a *fakeAgent, clock *time.Time, started time.Time) Agent) (rec Summary, built *fakeAgent, review *fakeAgent) {
	t.Helper()
	built = &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), built)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	if agent != nil {
		deps.Agent = agent(built, &clock, started)
	}
	review = &fakeAgent{eventsFn: func(call int) string { return reviews(call, &clock, started) }}
	deps.ReviewAgent = review
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		if checks > len(gates) || gates[checks-1] == "" {
			return "", "", nil
		}
		return gates[checks-1], "output for " + gates[checks-1], nil
	}
	c := testConfig(t, initRepo(t))
	c.AgentTimeout = loadSafeAgentTimeout
	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	return reported.last(t), built, review
}

// TestPrePRLoopFeedsAFailingGateAndOpenFindingsToTheSecondRound covers a fix
// round that leaves both a test gate failing and a finding its re-check still
// reports: the second round's prompt carries the finding and the gate's name
// and output, and a green second round leaves the run ready.
func TestPrePRLoopFeedsAFailingGateAndOpenFindingsToTheSecondRound(t *testing.T) {
	const finding = "the retry never bounds its attempts"
	rec, agent, _ := gateRoundsRun(t, []string{"", checkTest}, func(call int, _ *time.Time, _ time.Time) string {
		if call <= 2 {
			return reviewEvent(finding)
		}
		return reviewEvent("")
	}, nil)

	if agent.calls != 3 {
		t.Fatalf("build agent ran %d times, want the build round and two fix rounds", agent.calls)
	}
	if p := agent.prompts[2]; !strings.Contains(p, finding) || !strings.Contains(p, "`"+checkTest+"`") ||
		!strings.Contains(p, "output for "+checkTest) {
		t.Fatalf("second fix round prompt = %q, want the finding and the test gate with its output", p)
	}
	if !rec.Ready || rec.NeedsOwner || rec.LoopDetail != "" {
		t.Fatalf("ready = %v, needs owner = %v, detail = %q, want ready", rec.Ready, rec.NeedsOwner, rec.LoopDetail)
	}
}

// TestPrePRLoopEndsATestGateStillFailingAtTheRoundLimit covers a test gate the
// second fix round leaves failing too: no third round starts, the notes name
// the gate with the round limit and its output, and the run is marked for the
// owner rather than left a draft.
func TestPrePRLoopEndsATestGateStillFailingAtTheRoundLimit(t *testing.T) {
	rec, agent, _ := gateRoundsRun(t, []string{"", checkTest, checkTest}, func(call int, _ *time.Time, _ time.Time) string {
		if call == 1 {
			return reviewEvent("the retry never bounds its attempts")
		}
		return reviewEvent("")
	}, nil)

	if agent.calls != 3 {
		t.Fatalf("build agent ran %d times, want the build round and two fix rounds only", agent.calls)
	}
	if !strings.Contains(rec.LoopDetail, "checks: test failing after 2 fix rounds (round limit reached)\n\noutput for test") {
		t.Fatalf("loop detail = %q, want the gate, the round limit and its output", rec.LoopDetail)
	}
	if rec.Ready || rec.FindingsOnly || !rec.NeedsOwner || rec.StopReason != "" {
		t.Fatalf("ready = %v, findings only = %v, needs owner = %v, stop = %q, want the owner's",
			rec.Ready, rec.FindingsOnly, rec.NeedsOwner, rec.StopReason)
	}
}

// TestPrePRLoopEndsAFailingGateOutOfReviewTime covers the two ways the review
// stage's time ends the rounds while a gate fails: the second round never
// starts because the re-check left under reviewStartRoom, or it starts and
// times out on the stage's budget partway. Either way the notes name the gate
// after the one round that finished with the time spent, and the run is marked
// for the owner rather than drafted on a stop.
func TestPrePRLoopEndsAFailingGateOutOfReviewTime(t *testing.T) {
	t.Parallel()
	const finding = "the retry never bounds its attempts"
	tests := []struct {
		name      string
		reviews   func(call int, clock *time.Time, started time.Time) string
		agent     func(a *fakeAgent, clock *time.Time, started time.Time) Agent
		wantCalls int
		wantCut   string
	}{
		{"the round never started", func(call int, clock *time.Time, started time.Time) string {
			if call == 2 {
				*clock = started.Add(nfr1RunCap - nfr1CommitReserve - time.Minute)
			}
			if call == 1 {
				return reviewEvent(finding)
			}
			return reviewEvent("")
		}, nil, 2, ""},
		{"the round timed out partway", func(call int, _ *time.Time, _ time.Time) string {
			if call == 1 {
				return reviewEvent(finding)
			}
			return reviewEvent("")
		}, func(a *fakeAgent, clock *time.Time, started time.Time) Agent {
			return timingOutAgent{agent: a, clock: clock, started: started, at: nfr1RunCap, call: 3}
		}, 2, "fix round 2's edits not checked or re-reviewed (review time spent)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			rec, agent, _ := gateRoundsRun(t, []string{"", checkTest}, tt.reviews, tt.agent)

			if agent.calls != tt.wantCalls {
				t.Fatalf("build agent finished %d calls, want %d", agent.calls, tt.wantCalls)
			}
			if (tt.wantCut == "") == strings.Contains(rec.LoopDetail, "'s edits not") ||
				!strings.Contains(rec.LoopDetail, tt.wantCut) {
				t.Fatalf("loop detail = %q, want the cut-off round's edits named only when it ran: %q", rec.LoopDetail, tt.wantCut)
			}
			if !strings.Contains(rec.LoopDetail, "checks: test failing after 1 fix round (review time spent)\n\noutput for test") {
				t.Fatalf("loop detail = %q, want the gate named with the review time spent", rec.LoopDetail)
			}
			if rec.Ready || rec.FindingsOnly || !rec.NeedsOwner || rec.StopReason != "" || rec.Outcome != OutcomeBuilt {
				t.Fatalf("ready = %v, findings only = %v, needs owner = %v, stop = %q, outcome = %s, want the owner's built run",
					rec.Ready, rec.FindingsOnly, rec.NeedsOwner, rec.StopReason, rec.Outcome)
			}
		})
	}
}

// TestPrePRLoopRepairsBeforeTheReReviewWithoutSpendingAFixRound covers the
// repair round beside the fix rounds: round one leaves vet failing, the repair
// fixes it and a test gate then fails, so the second fix round gets the test
// output, and a green second round leaves the run ready.
func TestPrePRLoopRepairsBeforeTheReReviewWithoutSpendingAFixRound(t *testing.T) {
	rec, agent, review := gateRoundsRun(t, []string{"", checkVet, checkTest}, func(call int, _ *time.Time, _ time.Time) string {
		if call == 1 {
			return reviewEvent("the retry never bounds its attempts")
		}
		return reviewEvent("")
	}, nil)

	if agent.calls != 4 {
		t.Fatalf("build agent ran %d times, want the build round, the fix round, the repair and the second fix round", agent.calls)
	}
	if want := checkFeedbackPrompt(checkVet, "output for "+checkVet); !strings.Contains(agent.prompts[2], want) {
		t.Fatalf("repair round prompt = %q, want vet's", agent.prompts[2])
	}
	if want := checkFeedbackPrompt(checkTest, "output for "+checkTest); !strings.Contains(agent.prompts[3], want) {
		t.Fatalf("second fix round prompt = %q, want the test gate's output", agent.prompts[3])
	}
	if review.calls != 3 {
		t.Fatalf("review agent ran %d times, want the pass and one re-review per fix round", review.calls)
	}
	if !rec.Ready || rec.NeedsOwner || rec.LoopDetail != "" {
		t.Fatalf("ready = %v, needs owner = %v, detail = %q, want ready", rec.Ready, rec.NeedsOwner, rec.LoopDetail)
	}
}

// TestFixPromptBoundsTheGatesOutput holds a large gate output to
// checkFeedbackLimit in a fix round's prompt, with findings and without.
func TestFixPromptBoundsTheGatesOutput(t *testing.T) {
	failing := gateFailure{gate: checkTest, output: strings.Repeat("x", 4*checkFeedbackLimit)}
	for name, findings := range map[string][]pendingFinding{
		"the gate alone":   nil,
		"beside a finding": {{key: "a", text: "a"}},
	} {
		t.Run(name, func(t *testing.T) {
			p := fixPrompt(findings, failing)
			if !strings.Contains(p, "`"+checkTest+"`") || len(p) > checkFeedbackLimit+512 {
				t.Fatalf("prompt is %d bytes naming the gate = %v, want it bounded near %d", len(p),
					strings.Contains(p, checkTest), checkFeedbackLimit)
			}
		})
	}
}

// TestAStopClearsChecksFailed: a build whose checks never passed and whose commit
// then stopped carries the stop alone.
func TestAStopClearsChecksFailed(t *testing.T) {
	const secret = "sk-test-0123456789"
	deps, _, reported := testDeps(validObjects(), &fakeAgent{edit: edit("version.go", "package x\nconst k = \""+secret+"\"\n")})
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		return checkTest, "still failing", nil
	}
	c := testConfig(t, initRepo(t))
	c.Secrets = []string{secret}
	_, _ = Build(context.Background(), deps, c)
	sum := reported.last(t)
	if sum.StopReason != StopSecretInBranch || sum.ChecksFailed {
		t.Fatalf("stop = %q, checks failed = %v, want the stop alone", sum.StopReason, sum.ChecksFailed)
	}
	assertRecordable(t, c, sum)
}

// TestPrePRLoopClearsNeedsOwnerForAStopAndKeepsItForAnOutOfPlanEdit holds that
// a stop clears the owner flag a failing gate set, while an edit outside the
// plan leaves it set so the PR opens ready marked for the owner.
func TestPrePRLoopClearsNeedsOwnerForAStopAndKeepsItForAnOutOfPlanEdit(t *testing.T) {
	const secret = "sk-test-0123456789"
	for name, tt := range map[string]struct {
		file, content  string
		configure      func(*BuildConfig)
		wantStop       StopReason
		wantNeedsOwner bool
	}{
		"a stop": {"version.go", "package x\nconst k = \"" + secret + "\"\n",
			func(c *BuildConfig) { c.Secrets = []string{secret} }, StopSecretInBranch, false},
		"an out-of-plan edit": {"extra.go", "package x\n",
			func(c *BuildConfig) { c.Ticket.Size, c.Ticket.PlanFiles = "M", []string{"version.go"} }, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			agent := &fakeAgent{
				edit:   edit(tt.file, tt.content),
				events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
			}
			deps, _, reported := testDeps(validObjects(), agent)
			deps.ReviewAgent = &fakeAgent{eventsFn: func(call int) string {
				if call == 1 {
					return reviewEvent("the retry never bounds its attempts")
				}
				return reviewEvent("")
			}}
			deps.Checks = func(context.Context, string, []string) (string, string, error) {
				if agent.calls >= 2 {
					return checkTest, "output for test", nil
				}
				return "", "", nil
			}
			c := testConfig(t, initRepo(t))
			tt.configure(&c)

			_, _ = Build(context.Background(), deps, c)
			sum := reported.last(t)
			if sum.NeedsOwner != tt.wantNeedsOwner || sum.ChecksFailed || sum.Ready || sum.StopReason != tt.wantStop {
				t.Fatalf("needs owner = %v, ready = %v, stop = %q, want needs owner %v beside stop %q",
					sum.NeedsOwner, sum.Ready, sum.StopReason, tt.wantNeedsOwner, tt.wantStop)
			}
			if !strings.Contains(sum.LoopDetail, "checks: test failing after 2 fix rounds") && tt.wantStop == "" {
				t.Fatalf("loop detail = %q, want the gate the loop left failing", sum.LoopDetail)
			}
			assertRecordable(t, c, sum)
		})
	}
}

// clockAgent runs a fakeAgent and, on call, first moves clock to at after
// started, so a test can put a round's later steps out of the stage's time.
type clockAgent struct {
	agent   *fakeAgent
	clock   *time.Time
	started time.Time
	at      time.Duration
	call    int
}

func (a clockAgent) Run(ctx context.Context, dir, session, prompt, rules string, stdout, stderr io.Writer) error {
	if a.agent.calls+1 == a.call {
		*a.clock = a.started.Add(a.at)
	}
	return a.agent.Run(ctx, dir, session, prompt, rules, stdout, stderr)
}

// TestPrePRLoopEndsAFailingGateOutOfTimeLaterInTheRound covers the review
// stage's time running out after the second fix round's own call: under its
// checks, or under its re-review. Either way the run ends out of time with the
// gate it last saw failing, after the rounds whose checks finished, and is
// marked for the owner.
func TestPrePRLoopEndsAFailingGateOutOfTimeLaterInTheRound(t *testing.T) {
	t.Parallel()
	const finding = "the retry never bounds its attempts"
	reviewEnd := nfr1RunCap - nfr1CommitReserve
	tests := []struct {
		name        string
		checksSpend bool
		want        string
	}{
		{"under the checks", true, "fix round 2's edits not checked or re-reviewed (review time spent); " +
			"checks: test failing after 1 fix round (review time spent)"},
		{"under the re-review", false, "fix round 2's edits not re-reviewed (review time spent); " +
			"checks: test failing after 2 fix rounds (review time spent)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			agent := &fakeAgent{
				edit:   edit("version.go", "package x\n"),
				events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
			}
			deps, _, reported := testDeps(validObjects(), agent)
			started := time.Now()
			clock := started
			deps.Now = func() time.Time { return clock }
			review := &fakeAgent{eventsFn: func(call int) string {
				if call == 1 {
					return reviewEvent(finding)
				}
				return reviewEvent("")
			}}
			deps.ReviewAgent = review
			checks := 0
			deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
				checks++
				switch {
				case checks == 1:
					return "", "", nil
				case checks == 3 && tt.checksSpend:
					<-ctx.Done()
					return "", "", ctx.Err()
				}
				return checkTest, "output for test", nil
			}
			if tt.checksSpend {
				// The second fix round ends with 50ms of the stage left, so its
				// checks run out of it.
				deps.Agent = clockAgent{agent: agent, clock: &clock, started: started, at: reviewEnd - 50*time.Millisecond, call: 3}
			} else {
				deps.ReviewAgent = timingOutAgent{agent: review, clock: &clock, started: started, at: nfr1RunCap, call: 3}
			}
			c := testConfig(t, initRepo(t))
			c.AgentTimeout = loadSafeAgentTimeout

			if _, err := Build(context.Background(), deps, c); err != nil {
				t.Fatal(err)
			}
			rec := reported.last(t)
			if !strings.Contains(rec.LoopDetail, tt.want) {
				t.Fatalf("loop detail = %q, want %q", rec.LoopDetail, tt.want)
			}
			if rec.Ready || !rec.NeedsOwner || rec.StopReason != "" {
				t.Fatalf("ready = %v, needs owner = %v, stop = %q, want the owner's with no stop",
					rec.Ready, rec.NeedsOwner, rec.StopReason)
			}
		})
	}
}

// TestPrePRLoopEndsAnUnreviewedGateOnlyRoundFindingsOnly covers a second fix
// round given only a gate that its checks then pass, with no room left for its
// re-review: its change counts like a finding
// left open, so the run ends findings-only rather than ready or a bare draft.
func TestPrePRLoopEndsAnUnreviewedGateOnlyRoundFindingsOnly(t *testing.T) {
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	review := &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent("the retry never bounds its attempts")
		}
		return reviewEvent("")
	}}
	deps.ReviewAgent = review
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		switch checks {
		case 2:
			return checkTest, "output for test", nil
		case 3:
			clock = started.Add(nfr1RunCap - commitStepsFloor - time.Minute)
		}
		return "", "", nil
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	rec := reported.last(t)
	if review.calls != 2 {
		t.Fatalf("review agent ran %d times, want no re-review of the second round", review.calls)
	}
	if rec.Ready || !rec.FindingsOnly || rec.NeedsOwner || !strings.Contains(rec.LoopDetail, "fix round 2 not re-reviewed (") ||
		strings.Contains(rec.LoopDetail, "checks: ") {
		t.Fatalf("ready = %v, findings only = %v, needs owner = %v, detail = %q, want findings-only naming the unreviewed round and no gate",
			rec.Ready, rec.FindingsOnly, rec.NeedsOwner, rec.LoopDetail)
	}
}

// TestPrePRLoopDraftsAFindingsOnlyRoundThatRunsOutOfTime covers a fix round
// given findings alone, with every gate passing, that the review stage's time
// cuts off under its fix call, its checks or its re-review: no gate is failing,
// so nothing marks it for the owner or as findings-only, and the PR opens as a
// draft naming the stop.
func TestPrePRLoopDraftsAFindingsOnlyRoundThatRunsOutOfTime(t *testing.T) {
	t.Parallel()
	const finding = "the retry never bounds its attempts"
	reviewEnd := nfr1RunCap - nfr1CommitReserve
	for _, cut := range []string{"the fix call", "the checks", "the re-review"} {
		t.Run(cut, func(t *testing.T) {
			t.Parallel()
			agent := &fakeAgent{
				edit:   edit("version.go", "package x\n"),
				events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
			}
			deps, _, reported := testDeps(validObjects(), agent)
			started := time.Now()
			clock := started
			deps.Now = func() time.Time { return clock }
			review := &fakeAgent{events: reviewEvent(finding)}
			deps.ReviewAgent = review
			checks := 0
			deps.Checks = func(ctx context.Context, _ string, _ []string) (string, string, error) {
				checks++
				if checks == 2 && cut == "the checks" {
					<-ctx.Done()
					return "", "", ctx.Err()
				}
				return "", "", nil
			}
			switch cut {
			case "the fix call":
				deps.Agent = timingOutAgent{agent: agent, clock: &clock, started: started, at: nfr1RunCap, call: 2}
			case "the checks":
				deps.Agent = clockAgent{agent: agent, clock: &clock, started: started, at: reviewEnd - 50*time.Millisecond, call: 2}
			default:
				deps.ReviewAgent = timingOutAgent{agent: review, clock: &clock, started: started, at: nfr1RunCap, call: 2}
			}
			c := testConfig(t, initRepo(t))
			c.AgentTimeout = loadSafeAgentTimeout

			if _, err := Build(context.Background(), deps, c); err != nil {
				t.Fatal(err)
			}
			rec := reported.last(t)
			if rec.Ready || rec.NeedsOwner || rec.FindingsOnly || !strings.HasPrefix(rec.LoopDetail, "review: ") ||
				strings.Contains(rec.LoopDetail, "checks: ") {
				t.Fatalf("ready = %v, needs owner = %v, findings only = %v, detail = %q, want a draft naming the review's stop",
					rec.Ready, rec.NeedsOwner, rec.FindingsOnly, rec.LoopDetail)
			}
		})
	}
}

// TestPrePRLoopEndsAGateFailingAtTheLastRoundOnTheRoundLimit covers the second
// fix round leaving a gate failing with no room for its re-review: the last
// round stopped on the round limit, and the notes say so rather than the time.
func TestPrePRLoopEndsAGateFailingAtTheLastRoundOnTheRoundLimit(t *testing.T) {
	agent := &fakeAgent{
		edit:   edit("version.go", "package x\n"),
		events: `{"type":"step_finish","sessionID":"ses_1","part":{"tokens":{}}}` + "\n",
	}
	deps, _, reported := testDeps(validObjects(), agent)
	started := time.Now()
	clock := started
	deps.Now = func() time.Time { return clock }
	review := &fakeAgent{eventsFn: func(call int) string {
		if call == 1 {
			return reviewEvent("the retry never bounds its attempts")
		}
		return reviewEvent("")
	}}
	deps.ReviewAgent = review
	checks := 0
	deps.Checks = func(context.Context, string, []string) (string, string, error) {
		checks++
		if checks == 1 {
			return "", "", nil
		}
		if checks == 3 {
			clock = started.Add(nfr1RunCap - nfr1CommitReserve - time.Minute)
		}
		return checkTest, "output for test", nil
	}

	if _, err := Build(context.Background(), deps, testConfig(t, initRepo(t))); err != nil {
		t.Fatal(err)
	}
	rec := reported.last(t)
	if review.calls != 2 {
		t.Fatalf("review agent ran %d times, want the pass and the first round's re-review", review.calls)
	}
	if rec.Ready || !rec.NeedsOwner ||
		!strings.Contains(rec.LoopDetail, "checks: test failing after 2 fix rounds (round limit reached)") {
		t.Fatalf("ready = %v, needs owner = %v, detail = %q, want the owner's on the round limit",
			rec.Ready, rec.NeedsOwner, rec.LoopDetail)
	}
}

// TestPRMetaTrialRebaseReportsOnlyAConflict runs pr-meta's trial step as written:
// a branch that replays cleanly reports no conflict and one that conflicts
// reports one, neither leaves the checkout's HEAD moved or a worktree behind, and
// a rebase that fails for another reason fails the step rather than reading as
// a conflict.
func TestPRMetaTrialRebaseReportsOnlyAConflict(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	yml, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "run.yml"))
	if err != nil {
		t.Fatal(err)
	}
	run := string(yml)
	at := strings.Index(run, "      - id: trial\n")
	if at < 0 {
		t.Fatal("pr-meta has no trial step")
	}
	_, body, ok := strings.Cut(run[at:], "        run: |\n")
	if !ok {
		t.Fatal("the trial step has no run block")
	}
	var lines []string
	for line := range strings.Lines(body) {
		if strings.TrimSpace(line) != "" && !strings.HasPrefix(line, "          ") {
			break
		}
		lines = append(lines, strings.TrimPrefix(line, "          "))
	}
	script := strings.Join(lines, "")

	for _, tc := range []struct {
		name         string
		mainFile     string
		noIdentity   bool
		wantFail     bool
		wantConflict string
	}{
		{"main moved without a conflict", "other.txt", false, false, "false"},
		{"main moved with a conflict", "run.txt", false, false, "true"},
		{"a rebase that fails without a conflict", "other.txt", true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			git := func(cwd string, args ...string) string {
				t.Helper()
				cmd := exec.Command("git", append([]string{"-c", "user.name=setup", "-c", "user.email=setup@example.com"}, args...)...)
				cmd.Dir = cwd
				cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
				return strings.TrimSpace(string(out))
			}
			origin, work, other := filepath.Join(dir, "origin"), filepath.Join(dir, "work"), filepath.Join(dir, "other")
			git(dir, "init", "-q", "--bare", "-b", "main", origin)
			git(dir, "clone", "-q", origin, work)
			git(work, "commit", "-q", "--allow-empty", "-m", "base")
			git(work, "push", "-q", "origin", "HEAD:main")
			git(work, "checkout", "-q", "-b", "wingman/x-1-1")
			if err := os.WriteFile(filepath.Join(work, "run.txt"), []byte("run\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(work, "add", "run.txt")
			git(work, "commit", "-q", "-m", "the run's work")
			git(work, "checkout", "-q", "--detach", "main")
			temp := filepath.Join(dir, "temp")
			if err := os.MkdirAll(temp, 0o755); err != nil {
				t.Fatal(err)
			}
			git(work, "bundle", "create", "-q", filepath.Join(temp, "wingman.bundle"), "main..wingman/x-1-1")
			git(work, "branch", "-q", "-D", "wingman/x-1-1")
			git(dir, "clone", "-q", origin, other)
			if err := os.WriteFile(filepath.Join(other, tc.mainFile), []byte("main\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			git(other, "add", tc.mainFile)
			git(other, "commit", "-q", "-m", "main moved")
			git(other, "push", "-q", "origin", "HEAD:main")
			git(work, "fetch", "-q", "origin", "main")
			head := git(work, "rev-parse", "HEAD")

			output := filepath.Join(dir, "github_output")
			cmd := exec.Command("bash", "-e", "-c", script)
			cmd.Dir = work
			cmd.Env = append(os.Environ(), "HOME="+dir, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
				"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=user.useConfigOnly", "GIT_CONFIG_VALUE_0=true",
				"BRANCH=wingman/x-1-1", "GITHUB_RUN_ID=1", "GITHUB_SHA="+head, "GITHUB_OUTPUT="+output, "RUNNER_TEMP="+temp)
			if !tc.noIdentity {
				cmd.Env = append(cmd.Env, "GIT_COMMITTER_NAME="+CommitAuthorName, "GIT_COMMITTER_EMAIL="+CommitAuthorEmail)
			}
			if out, err := cmd.CombinedOutput(); (err != nil) != tc.wantFail {
				t.Fatalf("trial error = %v, want failure %v\n%s", err, tc.wantFail, out)
			}
			written, _ := os.ReadFile(output)
			if tc.wantConflict == "" {
				if strings.Contains(string(written), "conflict=") {
					t.Errorf("outputs = %q, want no conflict reported", written)
				}
			} else if !strings.Contains(string(written), "conflict="+tc.wantConflict+"\n") {
				t.Errorf("outputs = %q, want conflict=%s", written, tc.wantConflict)
			}
			if got := git(work, "rev-parse", "HEAD"); got != head {
				t.Errorf("the checkout's HEAD moved from %s to %s", head, got)
			}
			if !tc.wantFail {
				if _, err := os.Stat(filepath.Join(temp, "trial")); !os.IsNotExist(err) {
					t.Errorf("the trial worktree outlived the step: %v", err)
				}
			}
		})
	}
}
