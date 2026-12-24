package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

const ompTestModel = "opencode-go/deepseek-v4.1-flash"

func init() { addConformanceCase(ompConformance()) }

// ompConformance wires the omp adapter to the shared suite: a fake CLI
// replaying the recorded fixtures, and the plan's own rate card.
func ompConformance() harnessCase {
	rates, _ := providers.RatesFor(ompTestModel)
	return harnessCase{
		Name:          "omp",
		Model:         ompTestModel,
		ResumeFlag:    "--resume",
		ReadOnlyFlag:  "always-ask",
		BuildFlag:     "yolo",
		LimitByMarker: true,
		Rates:         rates,
		New: func(t *testing.T, fixture string) (Harness, func() []harnessInvocation, string) {
			bin, attempts := scriptedOmp(t, fixture)
			home := t.TempDir()
			return OmpHarness{Bin: bin, Key: conformanceKey, Home: home}, func() []harnessInvocation {
				var runs []harnessInvocation
				for _, a := range attempts() {
					runs = append(runs, harnessInvocation{Args: a.args, Stdin: a.stdin})
				}
				return runs
			}, home
		},
	}
}

// ompAttempt is one invocation the fake omp recorded.
type ompAttempt struct {
	args   []string
	env    []string
	stdin  string
	rules  string
	config string
}

// scriptedOmp writes a fake omp that replays the named recorded fixture: its
// events on stdout, its stderr and its exit code. The "unpriced" fixture is the
// normal run with omp's own cost figures removed.
func scriptedOmp(t *testing.T, fixture string) (bin string, attempts func() []ompAttempt) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the fake omp is a shell script, which Windows cannot execute")
	}
	dir := t.TempDir()
	abs := func(name string) string {
		p, err := filepath.Abs(filepath.Join("testdata", "omp", name))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	replay := fixture
	if fixture == "unpriced" {
		replay = "normal"
	}
	ndjson := abs(replay + ".ndjson")
	if fixture == "unpriced" {
		ndjson = filepath.Join(dir, "unpriced.ndjson")
		if err := os.WriteFile(ndjson, unpricedOmpEvents(t, abs("normal.ndjson")), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	exitRaw, err := os.ReadFile(abs(replay + ".exit"))
	if err != nil {
		t.Fatal(err)
	}
	bin, logDir := filepath.Join(dir, "omp"), filepath.Join(dir, "attempts")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	q := func(s string) string { return "'" + s + "'" }
	log := q(logDir+"/") + "$n"
	script := "#!/bin/sh\n" +
		"n=$(ls " + q(logDir) + " 2>/dev/null | grep -c '\\.args$')\n" +
		"printf '%s\\0' \"$@\" > " + log + ".args\n" +
		"env > " + log + ".env\n" +
		"cat > " + log + ".stdin\n" +
		"cat \"$PI_CODING_AGENT_DIR/AGENTS.md\" > " + log + ".rules 2>/dev/null || echo MISSING > " + log + ".rules\n" +
		"cat \"$PI_CODING_AGENT_DIR/config.yml\" > " + log + ".config 2>/dev/null || echo MISSING > " + log + ".config\n" +
		"cat " + q(ndjson) + "\n" +
		"cat " + q(abs(replay+".stderr")) + " >&2\n" +
		"exit " + strings.TrimSpace(string(exitRaw)) + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, func() []ompAttempt {
		entries, err := os.ReadDir(logDir)
		if err != nil {
			t.Fatal(err)
		}
		var bases []string
		for _, e := range entries {
			if base, ok := strings.CutSuffix(e.Name(), ".args"); ok {
				bases = append(bases, base)
			}
		}
		sort.Strings(bases)
		read := func(base, ext string) string {
			b, _ := os.ReadFile(filepath.Join(logDir, base+ext))
			return string(b)
		}
		var got []ompAttempt
		for _, base := range bases {
			got = append(got, ompAttempt{
				args:   strings.Split(strings.TrimRight(read(base, ".args"), "\x00"), "\x00"),
				env:    strings.Split(strings.TrimSpace(read(base, ".env")), "\n"),
				stdin:  read(base, ".stdin"),
				rules:  read(base, ".rules"),
				config: read(base, ".config"),
			})
		}
		return got
	}
}

// unpricedOmpEvents is the recorded events at path with every message's cost
// figure removed.
func unpricedOmpEvents(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatal(err)
		}
		if msg, ok := ev["message"].(map[string]any); ok {
			if usage, ok := msg["usage"].(map[string]any); ok {
				delete(usage, "cost")
			}
		}
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		out = append(append(out, b...), '\n')
	}
	return out
}

// TestOmpAgentResumesUnderOneHomeWithTheKeyInItsEnvironment asserts a later
// round resumes the earlier session from the same HOME, that the key reaches
// omp in its environment under omp's own variable, that extensions and skills
// stay off, and that the rules head travels as the agent directory's user
// rules, removed on a round with none.
func TestOmpAgentResumesUnderOneHomeWithTheKeyInItsEnvironment(t *testing.T) {
	bin, attempts := scriptedOmp(t, "normal")
	home := t.TempDir()
	agent := OmpHarness{Bin: bin, Key: "omp-secret", Home: home}.Agent(ProfileBuild, ompTestModel)
	dir := t.TempDir()
	for _, tt := range []struct{ session, rules string }{
		{"", "# Rules\n"},
		{"ses_1", ""},
	} {
		var out, errBuf strings.Builder
		if err := agent.Run(context.Background(), dir, tt.session, "p", tt.rules, &out, &errBuf); err != nil {
			t.Fatal(err)
		}
	}
	got := attempts()
	if len(got) != 2 {
		t.Fatalf("omp ran %d times, want 2", len(got))
	}
	if i := slices.Index(got[1].args, "--resume"); i < 0 || i+1 >= len(got[1].args) || got[1].args[i+1] != "ses_1" {
		t.Errorf("round 2 args %v do not resume ses_1", got[1].args)
	}
	agentDir := filepath.Join(home, "agent")
	for i, a := range got {
		if want := []string{"# Rules\n", "MISSING\n"}[i]; a.rules != want {
			t.Errorf("attempt %d rules = %q, want %q", i, a.rules, want)
		}
		if !strings.Contains(a.config, "checkUpdate: false") || !strings.Contains(a.config, "enableProjectConfig: false") {
			t.Errorf("attempt %d config = %q, want the update check and project MCP off", i, a.config)
		}
		for _, want := range []string{"HOME=" + home, "PI_CODING_AGENT_DIR=" + agentDir, "OPENCODE_API_KEY=omp-secret"} {
			if !slices.Contains(a.env, want) {
				t.Errorf("attempt %d env lacks %s", i, want)
			}
		}
		if j := slices.Index(a.args, "--model"); j < 0 || a.args[j+1] != "opencode-go/deepseek-v4.1-flash" {
			t.Errorf("attempt %d args %v do not name omp's own model id", i, a.args)
		}
		if !slices.Contains(a.args, "--no-extensions") || !slices.Contains(a.args, "--no-skills") {
			t.Errorf("attempt %d args %v load extensions or skills", i, a.args)
		}
		if j := slices.Index(a.args, "--session-dir"); j < 0 || a.args[j+1] != filepath.Join(home, "sessions") {
			t.Errorf("attempt %d args %v keep sessions outside the run's HOME", i, a.args)
		}
	}
}

// TestOmpModelsWritesThePlansOutputCap asserts the plan's per-model ceiling
// reaches omp's own override file. Nothing in the embedded configuration
// carries one since the model that needed it was retired, so the caps are
// supplied here; omp asks its registry for the model's stated maximum, and an
// API that caps lower rejects the request outright (ling 3.1 Flash answered 400
// to max_tokens 64000 and 200 to 32768, run 37881527153).
func TestOmpModelsWritesThePlansOutputCap(t *testing.T) {
	got := ompModels("gemini", map[string]int{"gemini/gemini-3.8-flash": 32768})
	const want = "providers:\n  google:\n    modelOverrides:\n      \"gemini-3.8-flash\":\n        maxTokens: 32768\n"
	if got != want {
		t.Fatalf("ompModels = %q, want %q", got, want)
	}
}

// TestOmpAgentWritesNoOverrideFileWhenNothingIsCapped covers the wiring the
// hermetic test above cannot: with no configured model carrying a ceiling, an
// agent run must leave omp's own default in force and write no models.yml, so
// harness_omp.go's own path — the model's caps through providers.OutputCaps to
// the file — is exercised either way. A positive end-to-end case returns when a
// configured model carries a cap again.
func TestOmpAgentWritesNoOverrideFileWhenNothingIsCapped(t *testing.T) {
	bin, _ := scriptedOmp(t, "normal")
	home := t.TempDir()
	agent := OmpHarness{Bin: bin, Key: "k", Home: home}.Agent(ProfileBuild, ompTestModel)
	if err := agent.Run(context.Background(), t.TempDir(), "", "p", "", io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "agent", "models.yml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("models.yml stat = %v, want no file when no model is capped", err)
	}
}

// TestOmpModelsCapsOnlyThePlansOwnModels keeps the override file to the plan's
// own models: another plan's model has no ceiling here, and the file is left out
// entirely when nothing is capped, so omp keeps its own default.
func TestOmpModelsCapsOnlyThePlansOwnModels(t *testing.T) {
	for name, caps := range map[string]map[string]int{
		"no caps":           nil,
		"another plan only": {"other/plan/model": 10},
		"a bare model id":   {"deepseek-v4.1-flash": 10},
		"an empty model id": {"opencode-go/": 10},
	} {
		if got := ompModels("opencode-go", caps); got != "" {
			t.Errorf("%s: ompModels = %q, want no file", name, got)
		}
	}
}

// TestOmpAgentChoosesTheApprovalMode asserts only the build profile runs
// unprompted; plan and review need approval no headless run can give (AC2),
// and only a diff review runs with no tools and low thinking.
func TestOmpAgentChoosesTheApprovalMode(t *testing.T) {
	bin, attempts := scriptedOmp(t, "readonly")
	harness := OmpHarness{Bin: bin, Key: "k", Home: t.TempDir()}
	for name, tt := range map[string]struct {
		profile Profile
		// tail is every argument from the approval mode on.
		tail []string
	}{
		"build":       {ProfileBuild, []string{"yolo"}},
		"plan":        {ProfilePlan, []string{"always-ask"}},
		"review":      {ProfileReview, []string{"always-ask"}},
		"diff review": {ProfileDiffReview, []string{"always-ask", "--no-tools", "--thinking=low"}},
	} {
		t.Run(name, func(t *testing.T) {
			before := len(attempts())
			var out, errBuf strings.Builder
			if err := harness.Agent(tt.profile, ompTestModel).Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf); err != nil {
				t.Fatal(err)
			}
			got := attempts()[before:]
			if len(got) != 1 {
				t.Fatalf("omp ran %d times, want 1", len(got))
			}
			args := got[0].args
			i := slices.Index(args, "--approval-mode")
			if i < 0 || !slices.Equal(args[i+1:], tt.tail) {
				t.Fatalf("args = %v, want --approval-mode then %v", args, tt.tail)
			}
			if slices.ContainsFunc(args[:i], func(a string) bool {
				return a == "--no-tools" || strings.HasPrefix(a, "--thinking")
			}) {
				t.Fatalf("args = %v, want tools and thinking left to omp's defaults before the approval mode", args)
			}
		})
	}
}

// TestOmpAgentRefusesAModelOfAnotherPlan asserts the adapter runs only a
// named model of a plan it has a provider for, before starting omp — a model
// whose plan it maps no provider to, or whose id carries no model, included.
func TestOmpAgentRefusesAModelOfAnotherPlan(t *testing.T) {
	for _, model := range []string{"other/model", "opencode-go/", "command-code/deepseek/deepseek-v4.1-flash"} {
		t.Run(model, func(t *testing.T) {
			bin, attempts := scriptedOmp(t, "normal")
			agent := OmpHarness{Bin: bin, Key: "k", Home: t.TempDir()}.Agent(ProfileBuild, model)
			var out, errBuf strings.Builder
			if err := agent.Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf); err == nil {
				t.Fatal("the omp agent ran a model it cannot map")
			}
			if len(attempts()) != 0 {
				t.Fatal("omp started for a model it cannot map")
			}
		})
	}
}

// TestOmpAgentNeedsAHomeAndAKey asserts a harness with no HOME refuses to run,
// and one with no key is not ready (AC7).
func TestOmpAgentNeedsAHomeAndAKey(t *testing.T) {
	var out, errBuf strings.Builder
	err := OmpAgent{Bin: "omp", Key: "k", Model: ompTestModel}.Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf)
	if err == nil || !strings.Contains(err.Error(), "home") {
		t.Fatalf("err = %v, want the missing home refused", err)
	}
	if err := (OmpHarness{}).Ready("opencode-go"); err == nil || !strings.Contains(err.Error(), "OPENCODE_API_KEY") {
		t.Fatalf("Ready = %v, want the missing key named", err)
	}
}

// TestTranslateOmpEvents pins the event translation: the session line, one
// timed step per assistant request with omp's own figures, one text part per
// assistant text, each step carrying the calls its own request made — one that
// ran, with the path it touched, and never one that was refused — and a
// turn-fatal error echoed to stderr.
func TestTranslateOmpEvents(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"session","version":3,"id":"ses_1"}`,
		`{"type":"message_end","message":{"role":"user","content":[{"type":"text","text":"prompt"}],"timestamp":1}}`,
		`{"type":"message_end","message":{"role":"assistant","timestamp":1791413995593,"stopReason":"toolUse",` +
			`"content":[{"type":"thinking","thinking":"hm"},{"type":"text","text":"first"}],` +
			`"usage":{"input":10,"output":3,"cacheRead":4,"cacheWrite":5,"reasoningTokens":2,"cost":{"total":0.5}}}}`,
		`{"type":"tool_execution_start","toolCallId":"c1","toolName":"read","args":{"path":"README.md"}}`,
		`{"type":"tool_execution_end","toolCallId":"c1","toolName":"read","result":{},"isError":false}`,
		`{"type":"tool_execution_start","toolCallId":"c2","toolName":"edit","args":{"path":"a.go"}}`,
		`{"type":"tool_execution_end","toolCallId":"c2","toolName":"edit","result":{},"isError":true}`,
		`{"type":"tool_execution_start","toolCallId":"c3","toolName":"bash","args":{"command":"ls -a"}}`,
		`{"type":"tool_execution_end","toolCallId":"c3","toolName":"bash","result":{},"isError":false}`,
		`{"type":"message_end","message":{"role":"toolResult","content":[{"type":"text","text":"tool output"}]}}`,
		`{"type":"message_end","message":{"role":"assistant","timestamp":1791413997525,"stopReason":"error",` +
			`"errorMessage":"insufficient balance","content":[{"type":"text","text":"last"}],"usage":{"input":1,"output":1}}}`,
	}, "\n")
	var stdout, stderr strings.Builder
	if err := translateOmpEvents(strings.NewReader(stream), t.TempDir(), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	out := stdout.String()
	if got, _ := SessionID(strings.NewReader(out)); got != "ses_1" {
		t.Errorf("session = %q, want ses_1", got)
	}
	if u, _ := SumUsage(strings.NewReader(out)); u != (Usage{Input: 11, Output: 4, Reasoning: 2, CacheRead: 4, CacheWrite: 5, Cost: 0.5, Steps: 2}) {
		t.Errorf("usage = %+v, want the two requests' own counts and figures", u)
	}
	if !strings.Contains(out, `"time":1791413995593`) {
		t.Errorf("the steps carry no request time:\n%s", out)
	}
	var steps []event
	if err := scanEvents(strings.NewReader(out), func(e event) {
		if e.Type == "step_finish" {
			steps = append(steps, e)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(steps) != 2 {
		t.Fatalf("steps = %d, want the two requests", len(steps))
	}
	want := []ToolUse{{Tool: "read", Path: "README.md"}, {Tool: "bash"}}
	if !slices.Equal(steps[0].Part.Tools, want) {
		t.Fatalf("first step's calls = %+v, want %+v: a refused edit is not what the request did", steps[0].Part.Tools, want)
	}
	if len(steps[1].Part.Tools) != 0 {
		t.Fatalf("second step's calls = %+v, want none", steps[1].Part.Tools)
	}
	if steps[0].Part.ContextTokens != 14 || steps[1].Part.ContextTokens != 1 {
		t.Fatalf("context tokens = %d, %d, want input plus cache read: 14 and 1", steps[0].Part.ContextTokens, steps[1].Part.ContextTokens)
	}
	if strings.Contains(out, "prompt") || strings.Contains(out, "tool output") {
		t.Errorf("a user or tool message was translated:\n%s", out)
	}
	if got, _ := FinalText(strings.NewReader(out)); got != "last" {
		t.Errorf("final text = %q, want the last assistant text", got)
	}
	if got, ok, _ := LastError(strings.NewReader(out)); !ok || got != "insufficient balance" {
		t.Errorf("structured error = %q, %v; want the turn-fatal message", got, ok)
	}
	if !strings.Contains(stderr.String(), "insufficient balance") {
		t.Errorf("stderr %q does not carry the turn-fatal error", stderr.String())
	}
}

// TestOmpHarnessClassifyKeepsTheBuildMarkers asserts the build path still reads
// an allowance marker from either the adapter's framed line or a bare phrase,
// so a failed model advances to its fallback as before.
func TestOmpHarnessClassifyKeepsTheBuildMarkers(t *testing.T) {
	var stdout, stderr strings.Builder
	msg := `{"type":"message_end","message":{"role":"assistant","stopReason":"error","errorMessage":"402 Insufficient balance"}}`
	if err := translateOmpEvents(strings.NewReader(msg), t.TempDir(), &stdout, &stderr); err != nil {
		t.Fatal(err)
	}
	for name, tail := range map[string]string{"the framed report": stderr.String(), "a bare marker": "quota exceeded"} {
		t.Run(name, func(t *testing.T) {
			if outcome, reason := (OmpHarness{}).Classify(tail, errors.New("exit status 1")); outcome != OutcomeBudgetStop || reason != StopAllowanceExhausted {
				t.Fatalf("classified %s/%s, want the allowance stop", outcome, reason)
			}
		})
	}
}

// TestOmpHarnessReportReadsTheStructuredError asserts a review merge reads
// omp's structured error event alone: model text, a malformed line or an
// empty stream names nothing, the last error wins, and a reported allowance or
// unavailability reaches its closed state.
func TestOmpHarnessReportReadsTheStructuredError(t *testing.T) {
	for name, tt := range map[string]struct {
		stdout  string
		outcome Outcome
		reason  StopReason
	}{
		"a reported allowance":       {structuredError("quota exceeded"), OutcomeBudgetStop, StopAllowanceExhausted},
		"a reported unavailability":  {structuredError("model unavailable"), OutcomeInfraFailure, StopModelUnavailable},
		"model text carrying a line": {`{"type":"text","part":{"text":"omp error: quota exceeded"}}` + "\n", OutcomeAgentFailed, StopAgentExit},
		"a bare text marker":         {`{"type":"text","part":{"text":"quota exceeded"}}` + "\n", OutcomeAgentFailed, StopAgentExit},
		"a non-error event":          {`{"type":"step_finish"}` + "\n", OutcomeAgentFailed, StopAgentExit},
		"a malformed event":          {`{"type":"error","message":` + "\n", OutcomeAgentFailed, StopAgentExit},
		"an empty stream":            {"", OutcomeAgentFailed, StopAgentExit},
		"the last error wins":        {structuredError("quota exceeded") + structuredError("model unavailable"), OutcomeInfraFailure, StopModelUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			if outcome, reason := (OmpHarness{}).ClassifyReport(tt.stdout, errors.New("exit status 1")); outcome != tt.outcome || reason != tt.reason {
				t.Fatalf("classified %s/%s, want %s/%s", outcome, reason, tt.outcome, tt.reason)
			}
		})
	}
}

// TestOmpHarnessReportNamesAContainerThatCouldNotRun: docker failing to start
// the agent is an infrastructure failure, whatever the stream carries.
func TestOmpHarnessReportNamesAContainerThatCouldNotRun(t *testing.T) {
	h := OmpHarness{Container: AgentContainer{Image: "agent"}}
	if outcome, reason := h.ClassifyReport(structuredError("quota exceeded"), exitWith(t, 125)); outcome != OutcomeInfraFailure || reason != StopAgentContainer {
		t.Fatalf("classified %s/%s, want the container failure", outcome, reason)
	}
}

// TestBuildRunsTheOmpHarnessFromTheRecordedFixtures drives the real adapter
// against the recorded normal run: the recorded usage, final text and session
// reach the Step, priced from the plan's card at the off-peak hour it ran in.
func TestBuildRunsTheOmpHarnessFromTheRecordedFixtures(t *testing.T) {
	bin, _ := scriptedOmp(t, "normal")
	deps, completions, reported := testDeps(validObjects(), nil)
	orders := planOrders(map[string][]string{"opencode-go": {"omp"}, "p": {"p"}})
	deps.Agent = newRouter(orders, ProfileBuild, OmpHarness{Bin: bin, Key: "k", Home: t.TempDir()}, fakeHarness{})
	c := testConfig(t, initRepo(t))
	c.Model = ompTestModel
	c.ReviewModels = []string{"p/r"}

	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	step := reported.last(t).Steps[0]
	tokens := step.Tokens
	tokens.Cost = 0
	if want := (Usage{Input: 5398, Output: 81, Reasoning: 6, CacheRead: 9344, Steps: 2}); tokens != want {
		t.Fatalf("tokens = %+v, want %+v", tokens, want)
	}
	// 5398 x $0.15 + 81 x $0.60 + 9344 x $0.003, per million: off-peak, 23:00 UTC.
	if !approxEqual(step.Tokens.Cost, 0.000886332) {
		t.Fatalf("cost = %v, want the off-peak card's 0.000886332", step.Tokens.Cost)
	}
	events := string(completions[step.CompletionsObject])
	for _, want := range []string{`"sessionID":"01a11898-4774-76ed-9370-94b04bae6811"`, `"text":"done"`} {
		if !strings.Contains(events, want) {
			t.Errorf("translated events do not carry %s:\n%s", want, events)
		}
	}
}

// ompInstall finds a workflow's install of omp, from the workspace or from the
// directory the step changes into.
var ompInstall = regexp.MustCompile(`(?m)^\s+bun install --frozen-lockfile --cwd tools/omp$|/tools/omp"\n\s+bun install --frozen-lockfile$`)

// TestWorkflowsInstallThePinnedOmp asserts the workflows that run an agent
// install omp from its lockfile with bun and check the pinned version.
func TestWorkflowsInstallThePinnedOmp(t *testing.T) {
	for _, name := range []string{"model.yml", "fix-round.yml", "rebase-repair.yml", "plan-smoke.yml", "review-smoke.yml"} {
		b, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", name))
		if err != nil {
			t.Fatal(err)
		}
		yml := string(b)
		if !ompInstall.MatchString(yml) {
			t.Errorf("%s does not install tools/omp from its lockfile", name)
		}
		for _, want := range []string{
			"uses: oven-sh/setup-bun@",
			"/node_modules/.bin\" >> \"$GITHUB_PATH\"",
			`node_modules/.bin/omp --version)" = "omp/$(jq -r '.dependencies["@oh-my-pi/pi-coding-agent"]' `,
			"OPENCODE_API_KEY: ${{ secrets.OPENCODE_API_KEY }}",
		} {
			if !strings.Contains(yml, want) {
				t.Errorf("%s has no %q", name, want)
			}
		}
	}
}

// TestOmpRunsOnOneBunVersion holds every bun that runs omp to one version: the
// one each workflow installing omp sets up on the runner host, and the one the
// agent image copies in. Nothing else ties them together, so bumping one pin
// leaves omp on two runtimes depending on where a step runs it.
func TestOmpRunsOnOneBunVersion(t *testing.T) {
	root := filepath.Join("..", "..")
	workflowPin := regexp.MustCompile(`(?m)^\s+bun-version:\s*["']?([^"'\s]+)["']?\s*$`)
	imagePin := regexp.MustCompile(`(?m)^FROM oven/bun:(\d+\.\d+\.\d+)\S*`)
	pins := map[string]string{}
	pin := func(name string, re *regexp.Regexp) {
		raw, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		m := re.FindAllStringSubmatch(string(raw), -1)
		if len(m) != 1 {
			t.Fatalf("%s pins bun %d times, want once", name, len(m))
		}
		pins[name] = m[0][1]
	}

	workflows, err := filepath.Glob(filepath.Join(root, ".github", "workflows", "*.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range workflows {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if ompInstall.Match(raw) {
			pin(filepath.ToSlash(filepath.Join(".github", "workflows", filepath.Base(path))), workflowPin)
		}
	}
	pin("tools/agent/Dockerfile", imagePin)
	for _, name := range []string{".github/workflows/model.yml", ".github/workflows/fix-round.yml", ".github/workflows/rebase-repair.yml", ".github/workflows/plan-smoke.yml"} {
		if _, ok := pins[name]; !ok {
			t.Fatalf("%s no longer installs omp, so this check no longer covers it", name)
		}
	}

	names := slices.Sorted(maps.Keys(pins))
	if slices.ContainsFunc(names, func(n string) bool { return pins[n] != pins[names[0]] }) {
		var b strings.Builder
		for _, n := range names {
			b.WriteString("\n  " + n + ": " + pins[n])
		}
		t.Fatalf("omp runs on different bun versions; set one version in all of these:%s", b.String())
	}
}

// geminiTestModel is the free-tier model the second plan serves through omp.
const geminiTestModel = "gemini/gemini-3.8-flash"

// requireGeminiFixture skips the live-proof case until the fixture is recorded.
// It is captured by hand — an owner step — because it spends free-tier calls and
// needs the GEMINI_API_KEY repository secret.
func requireGeminiFixture(t *testing.T) {
	t.Helper()
	for _, name := range []string{"gemini-normal.ndjson", "gemini-normal.exit", "gemini-normal.stderr"} {
		if _, err := os.Stat(filepath.Join("testdata", "omp", name)); err != nil {
			t.Skipf("the live Gemini fixture is not recorded yet: capture %s by running the omp adapter once on %s with GEMINI_API_KEY set (testdata/omp/PACKAGE.txt)", name, geminiTestModel)
		}
	}
}

// TestOmpAgentReachesTheGeminiPlan replays the recorded live Gemini free-tier
// run: the adapter reaches the plan through omp's own google provider with the
// repository's key, and the free model answers. It skips until the fixture is
// recorded, which needs the GEMINI_API_KEY secret.
func TestOmpAgentReachesTheGeminiPlan(t *testing.T) {
	requireGeminiFixture(t)
	bin, attempts := scriptedOmp(t, "gemini-normal")
	var out strings.Builder
	h := OmpHarness{Bin: bin, Key: "gemini-key", Home: t.TempDir()}
	if err := h.Agent(ProfileBuild, geminiTestModel).Run(context.Background(), t.TempDir(), "", "p", "", &out, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := attempts()
	if len(got) != 1 {
		t.Fatalf("omp ran %d times, want 1", len(got))
	}
	if !slices.Contains(got[0].env, "GEMINI_API_KEY=gemini-key") {
		t.Fatal("env lacks GEMINI_API_KEY, so the free-tier key never reached the CLI")
	}
	if j := slices.Index(got[0].args, "--model"); j < 0 || got[0].args[j+1] != "google/"+strings.TrimPrefix(geminiTestModel, "gemini/") {
		t.Fatalf("args %v do not name omp's google provider and the plan's model", got[0].args)
	}
	u, err := SumUsage(strings.NewReader(out.String()))
	if err != nil {
		t.Fatal(err)
	}
	if u.Steps == 0 || u.Input == 0 {
		t.Fatalf("usage %+v carries no model step: the free-tier model answered nothing", u)
	}
	if text, _ := FinalText(strings.NewReader(out.String())); text == "" {
		t.Error("the free-tier run carries no final text")
	}
}

// TestOmpAgentReachesTheGoPlanOnItsOwnProviderAndKey asserts a Go model runs
// through omp's own opencode-go provider with the plan's key in
// OPENCODE_API_KEY, the variable that provider reads.
func TestOmpAgentReachesTheGoPlanOnItsOwnProviderAndKey(t *testing.T) {
	bin, attempts := scriptedOmp(t, "normal")
	h := OmpHarness{Bin: bin, Key: "go-key", Home: t.TempDir()}
	if err := h.Agent(ProfileBuild, "opencode-go/deepseek-v4.1-flash").Run(context.Background(), t.TempDir(), "", "p", "", io.Discard, io.Discard); err != nil {
		t.Fatal(err)
	}
	got := attempts()
	if len(got) != 1 || !slices.Contains(got[0].env, "OPENCODE_API_KEY=go-key") {
		t.Fatalf("attempts = %+v, want one run with the key in OPENCODE_API_KEY", got)
	}
	if j := slices.Index(got[0].args, "--model"); j < 0 || got[0].args[j+1] != "opencode-go/deepseek-v4.1-flash" {
		t.Fatalf("args %v do not name omp's opencode-go provider and the plan's model", got[0].args)
	}
}

// TestOmpHarnessKeysEachPlanOnItsOwnSecret asserts a harness built from the
// environment hands a model the key of that model's own plan, and reports a plan
// ready only when that plan's key is present.
func TestOmpHarnessKeysEachPlanOnItsOwnSecret(t *testing.T) {
	env := map[string]string{"GEMINI_API_KEY": "g-key", "OPENCODE_API_KEY": "go-key"}
	h := OmpHarness{Getenv: func(k string) string { return env[k] }}
	for model, want := range map[string]string{"gemini/m": "g-key", "opencode-go/m": "go-key"} {
		if got := h.Agent(ProfileBuild, model).(OmpAgent).Key; got != want {
			t.Errorf("Agent(%s).Key = %q, want %q", model, got, want)
		}
	}
	onlyGo := OmpHarness{Getenv: func(k string) string { return map[string]string{"OPENCODE_API_KEY": "go-key"}[k] }}
	if err := onlyGo.Ready("opencode-go"); err != nil {
		t.Errorf("Ready(opencode-go) = %v with its key set", err)
	}
	if err := onlyGo.Ready("gemini"); err == nil || !strings.Contains(err.Error(), "GEMINI_API_KEY") {
		t.Errorf("Ready(gemini) = %v, want the missing GEMINI_API_KEY named", err)
	}
}

// TestTranslateOmpEventsKeepsCallsOfARequestWithNoUsage asserts a successful edit in a message with no usage still counts as progress.
func TestTranslateOmpEventsKeepsCallsOfARequestWithNoUsage(t *testing.T) {
	stream := strings.Join([]string{
		`{"type":"message_end","message":{"role":"assistant","content":[]}}`,
		`{"type":"tool_execution_start","toolCallId":"c1","toolName":"edit","args":{"path":"a.go"}}`,
		`{"type":"tool_execution_end","toolCallId":"c1","toolName":"edit","isError":false}`,
		`{"type":"message_end","message":{"role":"assistant","usage":{"input":1}}}`,
		`{"type":"message_end","message":{"role":"assistant","usage":{"input":1}}}`,
	}, "\n")
	var out, errOut strings.Builder
	if err := translateOmpEvents(strings.NewReader(stream), "/repo", &out, &errOut); err != nil {
		t.Fatal(err)
	}
	var sum Summary
	if got := readProgress(strings.NewReader(out.String()), &sum); got.noProgress != 1 {
		t.Fatalf("no progress = %d, want 1: the usage-less request's edit counts", got.noProgress)
	}
	var tail strings.Builder
	if err := translateOmpEvents(strings.NewReader(strings.Join(strings.Split(stream, "\n")[:3], "\n")), "/repo", &tail, &errOut); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(tail.String(), `"tool":"edit"`) {
		t.Fatalf("a trailing usage-less edit is missing from the record:\n%s", tail.String())
	}
}

// TestOmpCapabilitiesMatchTheArgumentsOfAPlanningRun runs the plan profile on
// each plan the adapter reaches and asserts the command line carries what the
// capabilities claim, so changing the arguments fails here, not in the comparison.
func TestOmpCapabilitiesMatchTheArgumentsOfAPlanningRun(t *testing.T) {
	h := OmpHarness{Key: "k", Home: t.TempDir()}
	for plan, model := range map[string]string{"opencode-go": ompTestModel, "gemini": geminiTestModel} {
		t.Run(plan, func(t *testing.T) {
			caps := h.Capabilities(plan)
			if !caps.Headless.Known || !caps.StructuredOutput.Known {
				t.Fatalf("capabilities = %+v, want headless and structured output recorded", caps)
			}
			bin, attempts := scriptedOmp(t, "readonly")
			h := OmpHarness{Bin: bin, Key: "k", Home: t.TempDir()}
			var out, errBuf strings.Builder
			if err := h.Agent(ProfilePlan, model).Run(context.Background(), t.TempDir(), "", "p", "", &out, &errBuf); err != nil {
				t.Fatal(err)
			}
			got := attempts()
			if len(got) != 1 {
				t.Fatalf("omp ran %d times, want 1", len(got))
			}
			args := got[0].args
			if caps.Headless.Value && !slices.Contains(args, "-p") {
				t.Errorf("args %v lack -p, which Capabilities records as headless", args)
			}
			if i := slices.Index(args, "--mode"); caps.StructuredOutput.Value && (i < 0 || i+1 >= len(args) || args[i+1] != "json") {
				t.Errorf("args %v lack --mode json, which Capabilities records as structured output", args)
			}
		})
	}
}

func TestOmpCapabilitiesAreRecordedOnlyForAPlanItReaches(t *testing.T) {
	h := OmpHarness{}
	reached := providers.HarnessCapabilities{Headless: providers.Known(true), StructuredOutput: providers.Known(true)}
	for plan, want := range map[string]providers.HarnessCapabilities{
		"opencode-go": reached,
		"gemini":      reached,
		"unreached":   {},
	} {
		if got := h.Capabilities(plan); got != want {
			t.Errorf("Capabilities(%q) = %+v, want %+v", plan, got, want)
		}
	}
}
