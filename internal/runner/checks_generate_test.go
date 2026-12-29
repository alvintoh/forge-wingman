package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

const generateFields = `"generate":{"argv":["gen-cmd"]},"generated":["*_templ.go","web/static"]`

const generateChecksFile = `{` + oneGate + `,` + generateFields + `}`

func generateConfig(t *testing.T) *ChecksConfig {
	t.Helper()
	cfg, err := ParseChecksConfig([]byte(generateChecksFile))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// checkCalls is a CheckRunner that records each gate it is asked to run, and
// answers the format command, fmt-cmd, with format and generate with generate.
type checkCalls struct {
	gates    []string
	format   func(ctx context.Context, dir string) (failed bool, output string, err error)
	generate func(ctx context.Context, dir string) (failed bool, output string, err error)
	gate     func(dir string) (failed bool)
}

func (c *checkCalls) run(ctx context.Context, dir string, _ []string) (string, string, error) {
	cfg := checksConfigFrom(ctx)
	if cfg.beforeGates != nil {
		if err := cfg.beforeGates(ctx); err != nil {
			return "", "", err
		}
	}
	for _, g := range cfg.Gates {
		c.gates = append(c.gates, g.Name)
		command := c.generate
		if g.Argv[0] == "fmt-cmd" {
			command = c.format
		} else if g.Name != "generate" {
			if c.gate != nil && c.gate(dir) {
				return g.Name, "gate output", nil
			}
			continue
		}
		failed, output, err := command(ctx, dir)
		if err != nil {
			return "", "", err
		}
		if failed {
			return g.Name, output, nil
		}
	}
	return "", "", nil
}

// writes is a generate command that writes files and succeeds.
func writes(t *testing.T, files map[string]string) func(context.Context, string) (bool, string, error) {
	return func(_ context.Context, dir string) (bool, string, error) {
		for name, content := range files {
			writeRepoFile(t, dir, name, content)
		}
		return false, "", nil
	}
}

func generateWorktree(t *testing.T) Worktree {
	t.Helper()
	repo := initRepo(t)
	writeRepoFile(t, repo, ".gitignore", "bin/\n")
	writeRepoFile(t, repo, "a_templ.go", "a 1\n")
	writeRepoFile(t, repo, "infra/main.tf", "one\n")
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "files")
	wt, err := AddWorktree(t.Context(), repo, filepath.Join(t.TempDir(), "wt"), "wingman/x")
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

func TestParseChecksConfigReadsGenerate(t *testing.T) {
	entries := append([]string{"*_templ.go", "./web/static/", "web/static", "*.pb.go", "*" + strings.Repeat("a", 199)}, numbered(45, 3)...)
	cfg, err := ParseChecksConfig([]byte(`{` + oneGate + `,"generate":{"argv":["make","generate"]},"generated":` + jsonList(t, entries) + `}`))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(cfg.Generate.Argv, []string{"make", "generate"}) {
		t.Errorf("argv = %v", cfg.Generate.Argv)
	}
	if want := []string{"*_templ.go", "web/static", "*.pb.go"}; !slices.Equal(cfg.Generated[:3], want) || len(cfg.Generated) != 49 {
		t.Errorf("generated = %v, want 49 starting %v", cfg.Generated, want)
	}
	if cfg, err := ParseChecksConfig([]byte(`{` + oneGate + `}`)); err != nil || cfg.Generate != nil || cfg.Generated != nil {
		t.Errorf("a file without the fields = %+v, %v", cfg, err)
	}
}

func TestParseChecksConfigRejectsAnInvalidGenerate(t *testing.T) {
	const generate = `"generate":{"argv":["gen"]}`
	for _, tt := range []struct{ name, fields, want string }{
		{"over 50 entries", generate + `,"generated":` + jsonList(t, numbered(51, 3)), "at most 50"},
		{"an empty entry", `"generated":[""]`, "0 characters"},
		{"* alone", `"generated":["*"]`, "whole repository"},
		{"the repository itself", `"generated":["./"]`, "whole repository"},
		{"a 201-character path", `"generated":["` + strings.Repeat("a", 201) + `"]`, "201 characters"},
		{"a 201-character ending", `"generated":["*` + strings.Repeat("a", 200) + `"]`, "201 characters"},
		{"absolute", `"generated":["/web"]`, "relative"},
		{"leaves the repository", `"generated":["web/../../x"]`, "leaves the repository"},
		{"a * inside a path", `"generated":["web/*.css"]`, "plain path"},
		{"a second *", `"generated":["*_templ*.go"]`, "one leading *"},
		{"a ? in an ending", `"generated":["*.g?"]`, "one leading *"},
		{"a backslash in an ending", `"generated":["*\\x.go"]`, "one leading *"},
		{"a slash in an ending", `"generated":["*/x.go"]`, "one leading *"},
		{"a control character in an ending", `"generated":["*.go\u0007"]`, "control character"},
		{"a space after the *", `"generated":["* .go"]`, "whitespace"},
		{"a space before the *", `"generated":[" *.go"]`, "whitespace"},
		{"generated null", `"generated":null`, "must be a list"},
		{"generated a string", `"generated":"web"`, "generated"},
		{"generate with no generated", generate, "needs a generated list"},
		{"generate with an empty generated", generate + `,"generated":[]`, "needs a generated list"},
		{"generate with no argv", `"generate":{},"generated":["web"]`, "generate argv holds 0"},
		{"generate with a long argv", `"generate":{"argv":` + jsonList(t, numbered(21, 2)) + `},"generated":["web"]`, "generate argv holds 21"},
		{"generate null", `"generate":null,"generated":["web"]`, "generate must be an object"},
		{"generate with a dir", `"generate":{"argv":["gen"],"dir":"web"},"generated":["web"]`, `unknown field "dir"`},
		{"generate repeated", generate + `,` + generate, `"generate" is repeated`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseChecksConfig([]byte(`{` + oneGate + `,` + tt.fields + `}`))
			if !errors.Is(err, ErrChecksConfigInvalid) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want checks-config-invalid naming %q", err, tt.want)
			}
		})
	}
	_, err := ParseChecksConfig([]byte(`{"gates":[{"name":"generate","argv":["true"]}]}`))
	if !errors.Is(err, ErrChecksConfigInvalid) || !strings.Contains(err.Error(), `named "generate"`) {
		t.Errorf("a gate named generate = %v, want checks-config-invalid", err)
	}
}

func TestOutOfPlanFilesLeavesOutGeneratedOnes(t *testing.T) {
	cfg := &ChecksConfig{Generated: []string{"*_templ.go", "web/static", "gen.go"}}
	exempt := []string{"_templ.go", "a_templ.go", "x/y/b_templ.go", "web/static", "web/static/css/app.css", "gen.go"}
	kept := []string{"a_templ.go/x", "a_templ.go.orig", "a_TEMPL.go", "web", "web/statics", "x/web/static/a.css", "x/gen.go", "gen.go2"}
	edited := slices.Concat([]string{"planned.go"}, exempt, kept)
	if got := cfg.OutOfPlanFiles(edited, []string{"planned.go"}); !slices.Equal(got, kept) {
		t.Errorf("out of plan = %q, want %q", got, kept)
	}
	if got := cfg.UnplannedGenerated(edited, []string{"planned.go", "gen.go"}); !slices.Equal(got, exempt[:len(exempt)-1]) {
		t.Errorf("unplanned generated = %q, want %q", got, exempt[:len(exempt)-1])
	}
	var none *ChecksConfig
	if got := none.OutOfPlanFiles([]string{"a_templ.go"}, nil); !slices.Equal(got, []string{"a_templ.go"}) {
		t.Errorf("with no checks file = %q, want the file", got)
	}
}

func TestGenerateMayChangeOnlyWhatItsListMatches(t *testing.T) {
	remove := func(t *testing.T, path string) {
		if err := os.RemoveAll(path); err != nil {
			t.Fatal(err)
		}
	}
	link := func(t *testing.T, target, path string) {
		if err := os.Symlink(target, path); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name string
		// agent edits the worktree first, then command does.
		agent, command func(t *testing.T, dir string)
		want           []string
	}{
		{name: "nothing changes"},
		{name: "a generated file edited, added and removed", command: func(t *testing.T, dir string) {
			writeRepoFile(t, dir, "x/new_templ.go", "x")
			writeRepoFile(t, dir, "web/static/app.css", "x")
			remove(t, filepath.Join(dir, "a_templ.go"))
		}},
		{name: "a generated file the agent edited, deleted", agent: func(t *testing.T, dir string) {
			writeRepoFile(t, dir, "a_templ.go", "agent")
			writeRepoFile(t, dir, "b_templ.go", "agent")
		}, command: func(t *testing.T, dir string) {
			remove(t, filepath.Join(dir, "a_templ.go"))
			remove(t, filepath.Join(dir, "b_templ.go"))
		}},
		{name: "an ignored file", command: func(t *testing.T, dir string) { writeRepoFile(t, dir, "bin/tool", "x") }},
		{name: "a file rewritten as it was", command: func(t *testing.T, dir string) { writeRepoFile(t, dir, "README.md", "x\n") }},
		{name: "a tracked file", command: func(t *testing.T, dir string) { writeRepoFile(t, dir, "README.md", "y") }, want: []string{"README.md"}},
		{name: "a file the agent already edited", agent: func(t *testing.T, dir string) { writeRepoFile(t, dir, "README.md", "agent") },
			command: func(t *testing.T, dir string) { writeRepoFile(t, dir, "README.md", "tnega") }, want: []string{"README.md"}},
		{name: "a file the agent edited, put back", agent: func(t *testing.T, dir string) { writeRepoFile(t, dir, "README.md", "agent") },
			command: func(t *testing.T, dir string) { writeRepoFile(t, dir, "README.md", "x\n") }, want: []string{"README.md"}},
		{name: "a new file", command: func(t *testing.T, dir string) { writeRepoFile(t, dir, "stray.go", "x") }, want: []string{"stray.go"}},
		{name: "a deleted file", command: func(t *testing.T, dir string) { remove(t, filepath.Join(dir, "README.md")) }, want: []string{"README.md"}},
		{name: "the agent's new file deleted", agent: func(t *testing.T, dir string) { writeRepoFile(t, dir, "new.go", "x") },
			command: func(t *testing.T, dir string) { remove(t, filepath.Join(dir, "new.go")) }, want: []string{"new.go"}},
		{name: "an exec bit", command: func(t *testing.T, dir string) {
			if err := os.Chmod(filepath.Join(dir, "README.md"), 0o700); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"README.md"}},
		{name: "a symlink's target", agent: func(t *testing.T, dir string) { link(t, "README.md", filepath.Join(dir, "l")) },
			command: func(t *testing.T, dir string) {
				remove(t, filepath.Join(dir, "l"))
				link(t, "a_templ.go", filepath.Join(dir, "l"))
			}, want: []string{"l"}},
		{name: "a symlink to the same content in a file's place", command: func(t *testing.T, dir string) {
			writeRepoFile(t, dir, "web/static/copy", "x\n")
			remove(t, filepath.Join(dir, "README.md"))
			link(t, "web/static/copy", filepath.Join(dir, "README.md"))
		}, want: []string{"README.md"}},
		{name: "a directory swapped for a link outside", command: func(t *testing.T, dir string) {
			outside := t.TempDir()
			writeRepoFile(t, outside, "main.tf", "one\n")
			remove(t, filepath.Join(dir, "infra"))
			link(t, outside, filepath.Join(dir, "infra"))
		}, want: []string{"infra", "infra/main.tf"}},
		{name: "a directory swapped for a link to an ignored copy", command: func(t *testing.T, dir string) {
			writeRepoFile(t, dir, "bin/copy/main.tf", "one\n")
			remove(t, filepath.Join(dir, "infra"))
			link(t, "bin/copy", filepath.Join(dir, "infra"))
		}, agent: func(t *testing.T, dir string) { writeRepoFile(t, dir, ".gitignore", "bin/\ninfra\n") }, want: []string{"infra/main.tf"}},
		{name: "a directory the agent swapped for a link", agent: func(t *testing.T, dir string) {
			remove(t, filepath.Join(dir, "infra"))
			link(t, t.TempDir(), filepath.Join(dir, "infra"))
		}},
		{name: "a directory the agent swapped for a file", agent: func(t *testing.T, dir string) {
			remove(t, filepath.Join(dir, "infra"))
			writeRepoFile(t, dir, "infra", "x")
		}},
		{name: "a file nobody can read", agent: func(t *testing.T, dir string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads every file")
			}
			if err := os.Chmod(filepath.Join(dir, "README.md"), 0); err != nil {
				t.Fatal(err)
			}
		}, want: []string{"README.md"}},
		{name: "the checks file and a protected path", command: func(t *testing.T, dir string) {
			writeRepoFile(t, dir, ChecksConfigPath, "{}")
			writeRepoFile(t, dir, "infra/main.tf", "two")
		}, want: []string{".wingman/checks.json", "infra/main.tf"}},
		{name: "the agent's new file hidden by an ignore file", agent: func(t *testing.T, dir string) { writeRepoFile(t, dir, "x/new.go", "x") },
			command: func(t *testing.T, dir string) { writeRepoFile(t, dir, "x/.gitignore", "*\n") }, want: []string{"x/new.go"}},
		{name: "a repository under a generated path", command: func(t *testing.T, dir string) {
			writeRepoFile(t, dir, "web/static/lib/x", "x")
			mustGit(t, filepath.Join(dir, "web/static/lib"), "init", "-q")
		}, want: []string{"web/static/lib"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wt := generateWorktree(t)
			if tt.agent != nil {
				tt.agent(t, wt.Dir)
			}
			checks := &checkCalls{generate: func(context.Context, string) (bool, string, error) {
				if tt.command != nil {
					tt.command(t, wt.Dir)
				}
				return false, "", nil
			}}
			gate, _, err := runGenerate(t.Context(), checks.run, generateConfig(t), wt)
			if tt.want == nil {
				if gate != "" || err != nil {
					t.Fatalf("runGenerate = %q, %v, want a pass", gate, err)
				}
				return
			}
			var stop *StopError
			if !errors.As(err, &stop) || stop.Outcome != OutcomeStopped || stop.Reason != StopFormatterOutsideDiff {
				t.Fatalf("runGenerate = %q, %v, want a formatter-outside-diff stop", gate, err)
			}
			if want := `: "` + strings.Join(tt.want, `", "`) + `"`; !strings.HasSuffix(stop.Err.Error(), want) {
				t.Errorf("detail = %s, want it ending %s", stop.Err, want)
			}
		})
	}
}

func TestGenerateStopNamesAFewFiles(t *testing.T) {
	names := append([]string{"no such host.go"}, numbered(11, 3)...)
	got := namedFiles(names)
	if !strings.HasPrefix(got, `"n·o such host.go", `) || !strings.HasSuffix(got, " and 2 more") || strings.Count(got, `"`) != 20 {
		t.Errorf("namedFiles = %s", got)
	}
}

// TestGenerateIsJudgedHoweverItEnded holds a change outside the list to a stop
// when the command also failed, could not run, or outlasted the round.
func TestGenerateIsJudgedHoweverItEnded(t *testing.T) {
	for name, end := range map[string]func(cancel func()) (bool, string, error){
		"failed":         func(func()) (bool, string, error) { return true, "boom", nil },
		"docker failed":  func(func()) (bool, string, error) { return false, "", errors.New("no docker") },
		"the round over": func(cancel func()) (bool, string, error) { cancel(); return true, "stopped", nil },
	} {
		t.Run(name, func(t *testing.T) {
			wt := generateWorktree(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			checks := &checkCalls{generate: func(context.Context, string) (bool, string, error) {
				writeRepoFile(t, wt.Dir, "stray.go", "x")
				return end(cancel)
			}}
			if _, _, err := runGenerate(ctx, checks.run, generateConfig(t), wt); !outsideDiff(err) || !strings.Contains(err.Error(), "stray.go") {
				t.Fatalf("runGenerate = %v, want a stop naming stray.go", err)
			}
		})
	}
}

func TestGenerateStopsWhenItsChangesCannotBeRead(t *testing.T) {
	wt := generateWorktree(t)
	checks := &checkCalls{generate: func(context.Context, string) (bool, string, error) {
		return false, "", os.Rename(wt.Dir, wt.Dir+"-gone")
	}}
	if _, _, err := runGenerate(t.Context(), checks.run, generateConfig(t), wt); !outsideDiff(err) || !strings.Contains(err.Error(), "cannot tell") {
		t.Fatalf("runGenerate = %v, want a formatter-outside-diff stop", err)
	}
}

func TestGenerateFailsWhenTheRunnerNeverReadTheWorktree(t *testing.T) {
	passes := func(context.Context, string, []string) (string, string, error) { return "", "", nil }
	if gate, _, err := runGenerate(t.Context(), passes, generateConfig(t), generateWorktree(t)); gate != "" || err == nil {
		t.Errorf("runGenerate = %q, %v, want an error", gate, err)
	}
}

// TestReadingAHugeFileStopsAtTheDeadline reads a sparse file whose content takes
// far longer to hash than the deadline allows.
func TestReadingAHugeFileStopsAtTheDeadline(t *testing.T) {
	wt := generateWorktree(t)
	writeRepoFile(t, wt.Dir, "huge", "")
	if err := os.Truncate(filepath.Join(wt.Dir, "huge"), 1<<38); err != nil {
		t.Skipf("no sparse file here: %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	start := time.Now()
	if _, err := wt.fileStates(ctx); err == nil {
		t.Error("fileStates passed, want the deadline")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("fileStates took %s with a 1s deadline", took)
	}

	root, err := os.OpenRoot(wt.Dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	ctx, cancel = context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if got, err := readFileState(ctx, root, "huge"); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("readFileState = %+v, %v, want the deadline rather than an unreadable file", got, err)
	}
}

func TestReadFileStateReturnsAnEndedContext(t *testing.T) {
	dir := t.TempDir()
	writeRepoFile(t, dir, "a", "x")
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, name := range []string{"a", "missing"} {
		if got, err := readFileState(ctx, root, name); !errors.Is(err, context.Canceled) {
			t.Errorf("readFileState(%s) = %+v, %v, want the context's error", name, got, err)
		}
	}
}

func TestBuildCommitsWhatTheLastGenerateWrote(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, generateChecksFile)
	agent := &fakeAgent{}
	agent.edit = func(dir string) error {
		if err := edit("version.go", fmt.Sprintf("package x // %d\n", agent.calls))(dir); err != nil {
			return err
		}
		// The branch's own copy names another command and list.
		return edit(ChecksConfigPath, `{`+oneGate+`,"generate":{"argv":["other"]},"generated":["other"]}`)(dir)
	}
	deps, _, reported := testDeps(validObjects(), agent)
	checks := &checkCalls{}
	checks.generate = func(ctx context.Context, dir string) (bool, string, error) {
		if argv := checksConfigFrom(ctx).Gates[0].Argv; !slices.Equal(argv, []string{"gen-cmd"}) {
			t.Errorf("generate ran %v, want the starting commit's", argv)
		}
		return writes(t, map[string]string{"version_templ.go": readIfAny(filepath.Join(dir, "version.go"))})(ctx, dir)
	}
	checks.gate = func(dir string) bool {
		if got, want := readIfAny(filepath.Join(dir, "version_templ.go")), readIfAny(filepath.Join(dir, "version.go")); got != want {
			t.Errorf("the gates saw %q generated from %q", got, want)
		}
		return agent.calls == 1
	}
	deps.Checks = checks.run
	c := testConfig(t, repo)
	c.Ticket.Size, c.Ticket.PlanFiles = "M", []string{"version.go", ChecksConfigPath}
	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if want := []string{"generate", "a", "generate", "a"}; !slices.Equal(checks.gates, want) {
		t.Errorf("ran %v, want %v", checks.gates, want)
	}
	if got := mustGit(t, filepath.Join(c.TempDir, "wt"), "show", "HEAD:version_templ.go"); got != "package x // 2\n" {
		t.Errorf("committed %q, want what the last round generated", got)
	}
	if rec := reported.last(t); !rec.Ready || !slices.Contains(rec.EditedFiles, "version_templ.go") {
		t.Errorf("ready = %v with %v, want a ready PR: the plan need not name a generated file", rec.Ready, rec.EditedFiles)
	}
}

func TestBuildLeavesAnUnplannedFileBesideGeneratedOnesReady(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, generateChecksFile)
	deps, _, reported := testDeps(validObjects(), &fakeAgent{edit: edit("version.go", "package x\n")})
	deps.Checks = (&checkCalls{generate: writes(t, nil)}).run
	c := testConfig(t, repo)
	c.Ticket.Size, c.Ticket.PlanFiles = "M", []string{"other.go"}
	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if !reported.last(t).Ready {
		t.Error("a file neither planned nor generated kept the PR from opening ready")
	}
}

func TestARenameToAGeneratedNameDoesNotHideTheDeletedSource(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, generateChecksFile)
	writeRepoFile(t, repo, "hand.go", "package x\n\nfunc handWritten() string { return \"kept as it was\" }\n")
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "hand")
	agent := &fakeAgent{edit: func(dir string) error {
		return errors.Join(edit("version.go", "package x // 1\n")(dir), os.Rename(filepath.Join(dir, "hand.go"), filepath.Join(dir, "hand_templ.go")))
	}}
	deps, _, reported := testDeps(validObjects(), agent)
	deps.Checks = (&checkCalls{generate: writes(t, nil)}).run
	c := testConfig(t, repo)
	c.Ticket.Size, c.Ticket.PlanFiles = "M", []string{"version.go"}
	if _, err := Build(context.Background(), deps, c); err != nil {
		t.Fatal(err)
	}
	if rec := reported.last(t); !rec.Ready || !slices.Equal(rec.EditedFiles, []string{"hand.go", "hand_templ.go", "version.go"}) {
		t.Errorf("ready = %v with %v, want a ready build that names both sides", rec.Ready, rec.EditedFiles)
	}
}

func TestTheGuardScanLeavesOutGeneratedFiles(t *testing.T) {
	const guarded = "package x\n\nfunc f(err error) error {\n\tif err != nil {\n\t\treturn err\n\t}\n\treturn nil\n}\n"
	_, wt := newWorktree(t)
	writeRepoFile(t, wt.Dir, "page_templ.go", guarded)
	writeRepoFile(t, wt.Dir, "hand.go", guarded)
	deps, _, _ := testDeps(validObjects(), &fakeAgent{})
	deps.PackageTests = func(context.Context, string, string) (bool, string, error) { return false, "", nil }
	deps.ChecksConfig = &ChecksConfig{Generated: []string{"*_templ.go"}}
	findings, _, err := scanMutants(t.Context(), deps, wt, time.Now(), time.Hour, nil, nil, maxMutantsPerScan)
	if err != nil {
		t.Fatal(err)
	}
	if text := findingsText(findings); !strings.Contains(text, "hand.go") || strings.Contains(text, "page_templ.go") {
		t.Errorf("findings = %s, want hand.go's alone", text)
	}
}

func TestBuildFindsASecretInAGeneratedFile(t *testing.T) {
	const secret = "sk-generated-0123456789"
	repo := initRepo(t)
	commitChecksFile(t, repo, generateChecksFile)
	deps, _, _ := testDeps(validObjects(), &fakeAgent{edit: edit("version.go", "package x\n")})
	deps.Checks = (&checkCalls{generate: writes(t, map[string]string{"a_templ.go": secret})}).run
	c := testConfig(t, repo)
	c.Secrets = []string{secret}
	_, err := Build(context.Background(), deps, c)
	var stop *StopError
	if !errors.As(err, &stop) || stop.Reason != StopSecretInBranch {
		t.Fatalf("Build = %v, want a secret-in-branch stop", err)
	}
}

func TestBuildCommitsNothingWhenGenerateLeavesItsList(t *testing.T) {
	for name, tt := range map[string]struct {
		findings string
		stray    int
		phase    Phase
	}{
		"in the first round": {"", 1, PhaseBuild},
		"in a fix round":     {"the retry never bounds its attempts", 2, PhaseReview},
	} {
		t.Run(name, func(t *testing.T) {
			repo := initRepo(t)
			commitChecksFile(t, repo, generateChecksFile)
			agent := &fakeAgent{edit: edit("version.go", "package x\n")}
			deps, _, reported := testDeps(validObjects(), agent)
			deps.ReviewAgent = &fakeAgent{events: reviewEvent(tt.findings)}
			checks := &checkCalls{}
			checks.generate = func(ctx context.Context, dir string) (bool, string, error) {
				if agent.calls < tt.stray {
					return false, "", nil
				}
				return writes(t, map[string]string{"stray.go": "x"})(ctx, dir)
			}
			deps.Checks = checks.run
			c := testConfig(t, repo)
			res, err := Build(context.Background(), deps, c)
			if !outsideDiff(err) || res.BundlePath != "" {
				t.Fatalf("Build = %+v, %v, want a stop and no bundle", res, err)
			}
			rec := reported.last(t)
			if rec.Outcome != OutcomeStopped || rec.StopReason != StopFormatterOutsideDiff || rec.Phase != tt.phase || rec.Ready ||
				!strings.Contains(rec.StopDetail, "stray.go") {
				t.Errorf("record = %s/%s at %s, ready %v, detail %q", rec.Outcome, rec.StopReason, rec.Phase, rec.Ready, rec.StopDetail)
			}
			if got := strings.TrimSpace(mustGit(t, filepath.Join(c.TempDir, "wt"), "rev-list", "--count", headOf(t, repo)+"..HEAD")); got != "0" {
				t.Errorf("%s commits made, want none", got)
			}
			if last := checks.gates[len(checks.gates)-1]; last != "generate" {
				t.Errorf("%s ran after the stop", last)
			}
		})
	}
}

// TestAFailedGenerateGoesBackToTheAgent leaves a half-written file behind each
// failed run, which the next run finishes.
func TestAFailedGenerateGoesBackToTheAgent(t *testing.T) {
	for name, tt := range map[string]struct {
		failures  int
		wantGates []string
		ready     bool
		committed string
	}{
		"then passes":  {1, []string{"generate", "generate", "a"}, true, "whole"},
		"never passes": {99, []string{"generate", "generate", "generate"}, false, "half"},
	} {
		t.Run(name, func(t *testing.T) {
			repo := initRepo(t)
			commitChecksFile(t, repo, generateChecksFile)
			agent := &fakeAgent{edit: edit("version.go", "package x\n")}
			deps, _, reported := testDeps(validObjects(), agent)
			checks := &checkCalls{}
			checks.generate = func(ctx context.Context, dir string) (bool, string, error) {
				if agent.calls > tt.failures {
					return writes(t, map[string]string{"a_templ.go": "whole"})(ctx, dir)
				}
				writeRepoFile(t, dir, "a_templ.go", "half")
				return true, "templ: parse error in a.templ", nil
			}
			deps.Checks = checks.run
			c := testConfig(t, repo)
			if _, err := Build(context.Background(), deps, c); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(checks.gates, tt.wantGates) {
				t.Errorf("ran %v, want %v", checks.gates, tt.wantGates)
			}
			if p := agent.prompts[1]; !strings.Contains(p, "`generate`") || !strings.Contains(p, "templ: parse error in a.templ") {
				t.Errorf("rebuild prompt = %q, want generate and its output", p)
			}
			rec := reported.last(t)
			if rec.Ready != tt.ready || strings.Contains(rec.LoopDetail, "generate still failing") == tt.ready {
				t.Errorf("ready = %v, detail %q", rec.Ready, rec.LoopDetail)
			}
			if got := mustGit(t, filepath.Join(c.TempDir, "wt"), "show", "HEAD:a_templ.go"); got != tt.committed {
				t.Errorf("committed %q, want %q", got, tt.committed)
			}
		})
	}
}

func TestGenerateDoesNotRunWithoutAChangeOrAPassingStart(t *testing.T) {
	t.Run("the agent made no change", func(t *testing.T) {
		repo := initRepo(t)
		commitChecksFile(t, repo, generateChecksFile)
		deps, _, _ := testDeps(validObjects(), &fakeAgent{})
		checks := &checkCalls{generate: writes(t, map[string]string{"a_templ.go": "x"})}
		deps.Checks = checks.run
		if _, err := Build(context.Background(), deps, testConfig(t, repo)); err != nil {
			t.Fatal(err)
		}
		if len(checks.gates) != 0 {
			t.Errorf("ran %v with nothing to check", checks.gates)
		}
	})
	t.Run("the budget is already spent", func(t *testing.T) {
		wt, spent := generateWorktree(t), reviewBudgetSpent(time.Minute)
		checks := &checkCalls{}
		now := time.Now()
		d := BuildDeps{Now: func() time.Time { return now }, Logger: slog.New(slog.DiscardHandler), Checks: checks.run, ChecksConfig: generateConfig(t)}
		_, _, err := checksWithin(t.Context(), d, wt, &Summary{DurationsMS: map[string]int64{}}, now, 1, spent)
		if err != spent || len(checks.gates) != 0 {
			t.Errorf("checksWithin = %v after running %v, want the budget's own stop", err, checks.gates)
		}
	})
}

// TestARoundThatRunsOutInGenerate runs the budget out under the command.
func TestARoundThatRunsOutInGenerate(t *testing.T) {
	for name, stray := range map[string]bool{"inside its list": false, "outside its list": true} {
		t.Run(name, func(t *testing.T) {
			wt, cfg := generateWorktree(t), generateConfig(t)
			synctest.Test(t, func(t *testing.T) {
				spent := reviewBudgetSpent(time.Minute)
				checks := &checkCalls{generate: func(ctx context.Context, dir string) (bool, string, error) {
					<-ctx.Done()
					if stray {
						writeRepoFile(t, dir, "stray.go", "x")
					}
					return true, "stopped", nil
				}}
				d := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler), Checks: checks.run, ChecksConfig: cfg}
				_, _, err := checksWithin(t.Context(), d, wt, &Summary{DurationsMS: map[string]int64{}}, time.Now().Add(time.Minute), 1, spent)
				if stray != outsideDiff(err) || (!stray && err != spent) {
					t.Errorf("checksWithin = %v", err)
				}
				if !slices.Equal(checks.gates, []string{"generate"}) {
					t.Errorf("ran %v, want no gate after the command", checks.gates)
				}
			})
		})
	}
}

func TestFormatAndGenerateGetAGatesDockerCommand(t *testing.T) {
	wt := generateWorktree(t)
	c := testContainerChecks(t)
	for _, services := range [][]string{nil, {servicePostgres}} {
		for _, setup := range []*SetupCommand{nil, &setupTools} {
			t.Run(fmt.Sprintf("services %v, setup %v", services, setup != nil), func(t *testing.T) {
				logFile := fakePostgresDocker(t)
				cfg := &ChecksConfig{Gates: []CheckGate{{Name: "one", Argv: []string{"gate-cmd", "x"}, Dir: "."}},
					Services: services, Setup: setup, Format: &FormatCommand{Argv: []string{"fmt-cmd", "x"}}, Generate: &GenerateCommand{Argv: []string{"gen-cmd", "x"}}, Generated: []string{"web"}}
				d := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler), Checks: c.Run, ChecksConfig: cfg}
				gate, out, err := timedChecks(t.Context(), d, &Summary{DurationsMS: map[string]int64{}}, wt, 1)
				if gate != "" || err != nil {
					t.Fatalf("timedChecks = %q, %q, %v", gate, out, err)
				}
				// Each round's Postgres has a name of its own.
				flags := func(text string) []string {
					args := gateFlags(t, logFile, text)
					network := slices.Index(args, "--network") + 1
					if joined := strings.HasPrefix(args[network], "container:"+postgresPrefix); joined != (services != nil) {
						t.Errorf("%s has network %s", text, args[network])
					} else if joined {
						args[network] = "POSTGRES"
					} else if args[network] != "none" {
						t.Errorf("%s has network %s, want none", text, args[network])
					}
					return args
				}
				for _, command := range []string{"fmt-cmd", "gen-cmd"} {
					got, want := flags(command), flags("gate-cmd")
					want[slices.Index(want, "gate-cmd")] = command
					if !slices.Equal(got, want) {
						t.Errorf("%s\n%v\na gate\n%v", command, got, want)
					}
				}
			})
		}
	}
}

// fetchWrites makes each bun install fakeDocker logs leave an unignored
// node_modules in the worktree's web directory first.
func fetchWrites(t *testing.T, dir string) {
	t.Helper()
	docker, err := exec.LookPath("docker")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := `#!/bin/sh
case "$*" in *" install "*) mkdir -p "` + dir + `/web/node_modules" && date > "` + dir + `/web/node_modules/tool";; esac
exec "` + docker + `" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestGenerateGetsTheGatesPackages runs a generate that needs a package only a
// gate's directory installs, in a repository that does not ignore node_modules.
func TestGenerateGetsTheGatesPackages(t *testing.T) {
	const install = "/usr/local/bin/bun install --config=/dev/null --frozen-lockfile --ignore-scripts --cache-dir /cache/bun"
	for name, tt := range map[string]struct {
		env      map[string]string
		wantRuns []string
		wantGate string
		wantOut  string
	}{
		"fetched first": {nil, []string{install, "gen-cmd", install, "gate-cmd", "bun test", "bun lint"}, "", ""},
		"a failed fetch is named to a failed generate": {map[string]string{"DOCKER_FAKE_FAIL_FETCH": "1", "DOCKER_FAKE_FAIL": "gen-cmd"},
			[]string{install, "gen-cmd"}, "generate", "bun install failed before this gate"},
		"a fetch that hangs": {map[string]string{"DOCKER_FAKE_HANG": "install"}, []string{install}, "web", "bun install: stopped after 1s"},
	} {
		t.Run(name, func(t *testing.T) {
			wt := generateWorktree(t)
			writeRepoFile(t, wt.Dir, "web/package.json", "{}")
			logFile := fakeDocker(t)
			fetchWrites(t, wt.Dir)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			c := testContainerChecks(t)
			if tt.env["DOCKER_FAKE_HANG"] != "" {
				c.GateTimeout = time.Second
			}
			cfg := generateConfig(t)
			cfg.Gates = []CheckGate{{Name: "one", Argv: []string{"gate-cmd"}, Dir: "."}, {Name: "web", Argv: []string{"bun", "test"}, Dir: "web"},
				{Name: "lint", Argv: []string{"bun", "lint"}, Dir: "web"}}
			d := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler), Checks: c.Run, ChecksConfig: cfg}
			gate, out, err := timedChecks(t.Context(), d, &Summary{DurationsMS: map[string]int64{}}, wt, 1)
			if gate != tt.wantGate || err != nil || !strings.Contains(out, tt.wantOut) {
				t.Errorf("timedChecks = %q, %q, %v, want %q with %q", gate, out, err, tt.wantGate, tt.wantOut)
			}
			if got := imageCommands(t, packageCalls(t, logFile), c.Image); !slices.Equal(got, tt.wantRuns) {
				t.Errorf("containers ran\n%q\nwant\n%q", got, tt.wantRuns)
			}
			if readIfAny(filepath.Join(wt.Dir, "web/node_modules/tool")) == "" {
				t.Error("the fetch wrote nothing, so the test proves nothing about it")
			}
		})
	}
}

func TestNoGateRunsWhenTheStepBeforeThemFails(t *testing.T) {
	logFile, cfg, failed := fakeDocker(t), generateConfig(t), errors.New("unread")
	cfg.beforeGates = func(context.Context) error { return failed }
	gate, _, err := testContainerChecks(t).Run(withChecksConfig(t.Context(), cfg), initModule(t), nil)
	if gate != "" || !errors.Is(err, failed) {
		t.Errorf("Run = %q, %v, want the step's error", gate, err)
	}
	if got := gateCalls(t, logFile); len(got) != 0 {
		t.Errorf("ran %v", got)
	}
}

func TestGenerateNeverRunsOnTheHost(t *testing.T) {
	wt := generateWorktree(t)
	cfg := generateConfig(t)
	cfg.Generate.Argv = []string{"touch", "a_templ.go", "ran"}
	d := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler), Checks: RunChecks, ChecksConfig: cfg}
	if _, _, err := timedChecks(t.Context(), d, &Summary{DurationsMS: map[string]int64{}}, wt, 1); err == nil || !strings.Contains(err.Error(), "only the checks container") {
		t.Errorf("timedChecks = %v, want the host refused", err)
	}
	if _, err := os.Lstat(filepath.Join(wt.Dir, "ran")); err == nil {
		t.Error("the command ran on the host")
	}
}

func TestProbesDoNotRunGenerate(t *testing.T) {
	logFile := fakePostgresDocker(t)
	c, dir := testContainerChecks(t), initWebModule(t)
	ctx := withChecksConfig(t.Context(), generateConfig(t))
	if _, _, err := c.RunPackageTest(ctx, dir, "./x"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := c.RunWeb(ctx, dir, "test"); err != nil {
		t.Fatal(err)
	}
	calls := dockerCalls(t, logFile)
	if len(callsRunning(calls, "go test")) != 1 || len(callsRunning(calls, "bun test")) != 1 || len(callsRunning(calls, "gen-cmd")) != 0 {
		t.Errorf("docker calls = %v, want the two test runs and no generate", calls)
	}
}

func TestLiveGenerateRunsInAGatesContainer(t *testing.T) {
	logFile := recordRealDocker(t)
	repo := initRepo(t)
	writeRepoFile(t, repo, "go.mod", "module example.com/x\n\ngo 1.22\n")
	writeRepoFile(t, repo, "gen.go", "//go:build ignore\n\npackage main\n\nimport \"os\"\n\nfunc main() {\n\tb, _ := os.ReadFile(\"in.txt\")\n"+
		"\t_ = os.WriteFile(\"x_templ.go\", []byte(\"package x\\n\\nconst In = `\"+string(b)+\"`\\n\"), 0o644)\n}\n")
	writeRepoFile(t, repo, "in.txt", "one")
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "files")
	wt, err := AddWorktree(t.Context(), repo, filepath.Join(t.TempDir(), "wt"), "wingman/x")
	if err != nil {
		t.Fatal(err)
	}
	c := liveFetchChecks(t)
	c.GitCommonDir = filepath.Join(repo, ".git")
	round := func(script string) (string, string, error) {
		cfg := &ChecksConfig{Generate: &GenerateCommand{Argv: []string{"sh", "-c", script}}, Generated: []string{"*_templ.go"},
			Gates: []CheckGate{{Name: "current", Argv: []string{"sh", "-c", `grep -q "$(cat in.txt)" x_templ.go`}, Dir: "."}}}
		d := BuildDeps{Now: time.Now, Logger: slog.New(slog.DiscardHandler), Checks: c.Run, ChecksConfig: cfg}
		return checksFormatted(t.Context(), d, &Summary{DurationsMS: map[string]int64{}}, wt, 1)
	}
	const run = "go run gen.go"
	for _, in := range []string{"two", "three"} {
		writeRepoFile(t, wt.Dir, "in.txt", in)
		if gate, out, err := round(run + ` && ! curl -sS -m 5 https://sum.golang.org/latest`); gate != "" || err != nil {
			t.Fatalf("round = %q, %v:\n%s", gate, err, out)
		}
		if got := readIfAny(filepath.Join(wt.Dir, "x_templ.go")); !strings.Contains(got, "`"+in+"`") {
			t.Errorf("generated %q from %q", got, in)
		}
	}
	if gate, out, err := round("echo why; exit 3"); gate != "generate" || err != nil || !strings.Contains(out, "why") {
		t.Errorf("a failing command = %q, %q, %v", gate, out, err)
	}
	c.GateTimeout = 10 * time.Second // the package fetch before the command gets it too
	if gate, out, err := round("echo half > x_templ.go; sleep 60"); gate != "generate" || err != nil || !strings.Contains(out, "generate stopped") {
		t.Errorf("a command that ran too long = %q, %q, %v", gate, out, err)
	}
	c.GateTimeout = 0
	if _, _, err := round("ln -s /etc etc; git init -q x_templ.go.d; echo x > in.txt"); !outsideDiff(err) ||
		!strings.Contains(err.Error(), `"etc", "in.txt", "x_templ.go.d"`) {
		t.Errorf("a command that left its list = %v", err)
	}
	for _, call := range callsRunning(dockerCalls(t, logFile), "dst=/cache") {
		if name := flagValues(call, "--name")[0]; containerExists(t, name) {
			t.Errorf("%s still exists", name)
		}
	}
}
