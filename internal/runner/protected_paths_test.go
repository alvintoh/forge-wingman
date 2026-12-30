package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const oneGate = `"gates":[{"name":"a","argv":["true"]}]`

func jsonList(t *testing.T, entries []string) string {
	t.Helper()
	raw, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// numbered is n distinct strings of the given length.
func numbered(n, length int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%0*d", length, i)
	}
	return out
}

func TestParseChecksConfigReadsTheProtectedAndMergeChecksLists(t *testing.T) {
	cfg, err := ParseChecksConfig([]byte(`{` + oneGate + `,"protected":["infra","./infra/","deploy//prod/","a/../b","app/[my slug]"],"merge_checks":["check","build (ubuntu, 1.27)"]}`))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"infra", "deploy/prod", "b", "app/[my slug]"}; !slices.Equal(cfg.Protected, want) {
		t.Errorf("Protected = %q, want %q", cfg.Protected, want)
	}
	if want := []string{"check", "build (ubuntu, 1.27)"}; !slices.Equal(cfg.MergeChecks, want) {
		t.Errorf("MergeChecks = %q, want %q", cfg.MergeChecks, want)
	}

	paths, names := numbered(maxProtectedPaths, maxProtectedPathChars), numbered(maxMergeChecks, maxMergeCheckChars)
	paths[0], names[0] = strings.Repeat("é", maxProtectedPathChars), strings.Repeat("é", maxMergeCheckChars)
	cfg, err = ParseChecksConfig([]byte(`{` + oneGate + `,"protected":` + jsonList(t, paths) + `,"merge_checks":` + jsonList(t, names) + `}`))
	if err != nil || len(cfg.Protected) != maxProtectedPaths || len(cfg.MergeChecks) != maxMergeChecks {
		t.Fatalf("lists at their limits = %+v, %v; want both accepted", cfg, err)
	}

	cfg, err = ParseChecksConfig([]byte(`{` + oneGate + `,"protected":[]}`))
	if err != nil || len(cfg.Protected) != 0 || cfg.MergeChecks != nil {
		t.Fatalf("empty protected = %+v, %v; want it accepted as no paths", cfg, err)
	}
}

func TestParseChecksConfigRejectsInvalidLists(t *testing.T) {
	for _, tt := range []struct{ name, field, want string }{
		{"over 50 protected", `"protected":` + jsonList(t, numbered(51, 3)), "at most 50"},
		{"empty entry", `"protected":[""]`, "0 characters"},
		{"null entry", `"protected":[null]`, "0 characters"},
		{"201 characters", `"protected":["` + strings.Repeat("a", 201) + `"]`, "201 characters"},
		{"absolute", `"protected":["/infra"]`, "relative"},
		{"the parent", `"protected":[".."]`, "leaves the repository"},
		{"leaves the repository", `"protected":["infra/../../x"]`, "leaves the repository"},
		{"newline", `"protected":["infra\nneeds_owner="]`, "control character"},
		{"invalid UTF-8", "\"protected\":[\"infra\xff\"]", "invalid UTF-8"},
		{"backslash", `"protected":["infra\\prod"]`, "plain path"},
		{"pattern", `"protected":["infra/**"]`, "plain path"},
		{"single-character pattern", `"protected":["infra/?.tf"]`, "plain path"},
		{"leading space", `"protected":[" infra"]`, "whitespace"},
		{"trailing no-break space", `"protected":["infra\u00a0"]`, "whitespace"},
		{"repeated protected", `"protected":["infra"],"protected":[]`, `"protected" is repeated`},
		{"repeated gates", `"gates":[{"name":"b","argv":["true"]}]`, `"gates" is repeated`},
		{"repeated key written with an escape", `"protected":["infra"],"\u0070rotected":[]`, `"protected" is repeated`},
		{"protected null", `"protected":null`, "must be a list"},
		{"protected a string", `"protected":"infra"`, "protected"},
		{"case-variant key", `"Protected":["infra"]`, "unknown field"},
		{"no merge check", `"merge_checks":[]`, "1 to 10"},
		{"merge_checks null", `"merge_checks":null`, "1 to 10"},
		{"11 merge checks", `"merge_checks":` + jsonList(t, numbered(11, 2)), "1 to 10"},
		{"empty check name", `"merge_checks":[""]`, "0 characters"},
		{"101-character check name", `"merge_checks":["` + strings.Repeat("a", 101) + `"]`, "101 characters"},
		{"repeated check name", `"merge_checks":["check","go","check"]`, "unique"},
		{"control character in a check name", `"merge_checks":["go\u0007"]`, "control character"},
		{"merge_checks an object", `"merge_checks":{}`, "merge_checks"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := ParseChecksConfig([]byte(`{` + oneGate + `,` + tt.field + `}`))
			if !errors.Is(err, ErrChecksConfigInvalid) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want checks-config-invalid naming %q", err, tt.want)
			}
		})
	}
}

func TestPlanAndBuildStopBeforeTheAgentOnAnInvalidList(t *testing.T) {
	for _, field := range []string{`"protected":["/infra"]`, `"merge_checks":[]`} {
		t.Run(field, func(t *testing.T) {
			planner, builder := &fakeAgent{}, &fakeAgent{}
			planDeps, c := planStageDeps(t, planner)
			planDeps.Logger = slog.New(slog.DiscardHandler)
			commitChecksFile(t, c.Repo, `{`+oneGate+`,`+field+`}`)
			_, planErr := PlanStage(context.Background(), planDeps, c)

			repo := initRepo(t)
			commitChecksFile(t, repo, `{`+oneGate+`,`+field+`}`)
			buildDeps, _, _ := testDeps(validObjects(), builder)
			_, buildErr := Build(context.Background(), buildDeps, testConfig(t, repo))

			for stage, err := range map[string]error{"plan": planErr, "build": buildErr} {
				var stop *StopError
				if !errors.As(err, &stop) || stop.Reason != StopChecksConfigInvalid {
					t.Errorf("%s = %v, want a checks-config-invalid stop", stage, err)
				}
			}
			if planner.calls+builder.calls != 0 {
				t.Errorf("agent ran %d times planning and %d building, want 0", planner.calls, builder.calls)
			}
		})
	}
}

func TestATruncatedChecksFileIsNeverRecordedAsATransientFault(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, `{"gates":[`)
	deps, _, reported := testDeps(validObjects(), &fakeAgent{})
	c := testConfig(t, repo)
	if _, err := Build(context.Background(), deps, c); err == nil {
		t.Fatal("Build ran on a truncated checks file")
	}
	in := FinalizeInput{Identity: testIdentity, RunID: testRunID, AttemptID: c.AttemptID, Summary: encoded(t, reported.last(t)),
		RunResult: "failure", PRResult: "skipped"}
	rec, err := Finalize(context.Background(), seeded(t), &fakeLedger{}, nil, in, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if rec.StopReason != StopChecksConfigInvalid || !strings.Contains(rec.StopDetail, "unexpected EOF") {
		t.Fatalf("recorded %s: %q, want checks-config-invalid naming the unexpected EOF", rec.StopReason, rec.StopDetail)
	}
	if rec.Transient != "" {
		t.Fatalf("transient = %q, want none: a rerun reads the same file", rec.Transient)
	}
}

// TestRepositoryChecksConfigProtectsTheProtectedPaths keeps this repository's
// .wingman/checks.json in step with the terraform files and merge code it ships.
func TestRepositoryChecksConfigProtectsTheProtectedPaths(t *testing.T) {
	root := filepath.Join("..", "..")
	raw, err := os.ReadFile(filepath.Join(root, ChecksConfigPath))
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseChecksConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(root, "infra", "*.tf"))
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no infra/*.tf files found")
	}
	required := []string{
		"infra/apply-image.sh",
		"infra/settings.auto.tfvars",
		"cmd/runner/auto_merge.go",
		"cmd/runner/pr_meta.go",
		"cmd/runner/pr_review.go",
		"cmd/runner/pr_review_main_gate.go",
		"internal/dispatcher/auto_merge.go",
		"internal/runner/protected_paths.go",
	}
	for _, file := range files {
		required = append(required, filepath.ToSlash(filepath.Join("infra", filepath.Base(file))))
	}
	if len(cfg.Protected) != len(required) {
		t.Fatalf("protected has %d entries, want %d: %q", len(cfg.Protected), len(required), cfg.Protected)
	}
	for _, rel := range required {
		if !slices.Contains(cfg.Protected, rel) {
			t.Errorf("%s is missing from %s's protected list", rel, ChecksConfigPath)
		}
	}
	for _, rel := range cfg.Protected {
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			t.Errorf("%s is stale in %s: %v", rel, ChecksConfigPath, err)
		}
	}
}

func TestProtectedChangedMatchesAPathAndEverythingUnderIt(t *testing.T) {
	for _, tt := range []struct {
		name, protected, changed string
		want                     bool
	}{
		{"itself", "infra", "infra", true},
		{"a file under it", "infra", "infra/prod/main.tf", true},
		{"a longer sibling", "infra", "infrastructure/main.tf", false},
		{"a sibling file", "infra", "infra.tf", false},
		{"the same name deeper", "infra", "web/infra/x", false},
		{"another case", "infra", "Infra/main.tf", false},
		{"another normal form", "caf\u00e9", "cafe\u0301/x", false},
		{"its parent replaced", "deploy/prod", "deploy", true},
		{"a sibling under its parent", "deploy/prod", "deploy/dev", false},
		{"a generated file", "web/bun.lock", "web/bun.lock", true},
		{"the whole repository", ".", "a.go", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := (&ChecksConfig{Protected: []string{"other", tt.protected}}).ProtectedChanged([]string{"z.go", tt.changed})
			if want := []string{tt.protected}; tt.want != slices.Equal(got, want) || !tt.want && len(got) != 0 {
				t.Fatalf("ProtectedChanged = %q, want a match: %v", got, tt.want)
			}
		})
	}
	if got := (*ChecksConfig)(nil).ProtectedChanged([]string{"a"}); got != nil {
		t.Fatalf("no checks file protects %q, want nothing", got)
	}
	if got := (&ChecksConfig{Protected: []string{"."}}).ProtectedChanged(nil); got != nil {
		t.Fatalf("no change touches %q, want nothing", got)
	}
}

func TestOwnerPathsHoldsEveryFileUnderTheGitHubFolder(t *testing.T) {
	const action = ".github/actions/setup/action.yml"
	infra := &ChecksConfig{Protected: []string{"infra", ".github/workflows"}}
	for _, tt := range []struct {
		name    string
		cfg     *ChecksConfig
		changed []string
		want    []string
	}{
		{"with no checks file", nil, []string{"a.go", action}, []string{action}},
		{"with a file that protects nothing", &ChecksConfig{}, []string{action}, []string{action}},
		{"after a protected entry, sorted and once each", infra, []string{".github/z", action, "infra/a", ".github/z"}, []string{"infra", action, ".github/z"}},
		{"named by file, not by an entry there", infra, []string{".github/workflows/ci.yml"}, []string{".github/workflows/ci.yml"}},
		{"in another case", nil, []string{".GitHub/actions/x"}, []string{".GitHub/actions/x"}},
		{"the folder replaced", nil, []string{".github"}, []string{".github"}},
		{"a longer sibling", nil, []string{".github2/x", ".github.md"}, nil},
		{"the same name deeper", nil, []string{"web/.github/x"}, nil},
		{"nothing changed", infra, nil, nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.cfg.OwnerPaths(tt.changed); !slices.Equal(got, tt.want) {
				t.Fatalf("OwnerPaths = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestSplitOwnerPathsNamesTheFilesSafely(t *testing.T) {
	entries, clause := SplitOwnerPaths([]string{"infra", ".github/a`\n@someone", ".github/b"})
	if want := "2 files under `.github/`: ``.github/a`\\n@someone``, `.github/b`"; !slices.Equal(entries, []string{"infra"}) || clause != want {
		t.Fatalf("SplitOwnerPaths = %q, %q, want infra and %q", entries, clause, want)
	}
	many := make([]string, maxGitHubFilesNamed+3)
	for i := range many {
		many[i] = ".github/" + strings.Repeat("x", 4000)
	}
	if _, clause := SplitOwnerPaths(many); !strings.HasSuffix(clause, " and 3 more") || len(clause) > 10_000 {
		t.Fatalf("clause of %d bytes ends %q, want it cut short", len(clause), clause[max(0, len(clause)-20):])
	}
}

// TestCodeOwnersCoversTheGitHubFolder reads the last rule, the one GitHub applies
// where several match.
func TestCodeOwnersCoversTheGitHubFolder(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", githubDir, "CODEOWNERS"))
	if err != nil {
		t.Fatal(err)
	}
	last := ""
	for line := range strings.Lines(string(raw)) {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			last = line
		}
	}
	if want := "/.github/ @alvintoh"; last != want {
		t.Fatalf("the last CODEOWNERS rule is %q, want %q", last, want)
	}
}

func TestChangesChecksConfigCoversADirectoryInTheFilesPlace(t *testing.T) {
	if !ChangesChecksConfig([]string{ChecksConfigPath + "/x"}) {
		t.Fatal("a directory at the checks file's path is not a change to it")
	}
}

func TestProtectedChangedIncludesMigrationsAndOwnerPathsExcludesThem(t *testing.T) {
	cfg := &ChecksConfig{Protected: []string{"infra"}, Migrations: "db/migrations"}
	changed := []string{"db/migrations/001.sql", "a.go"}
	if got := cfg.ProtectedChanged(changed); !slices.Equal(got, []string{"db/migrations/001.sql"}) {
		t.Fatalf("ProtectedChanged = %q, want the migration file", got)
	}
	if got := cfg.OwnerPaths(changed); len(got) != 0 {
		t.Fatalf("OwnerPaths = %q, want nothing: migrations are judged by statement", got)
	}
	if got := (*ChecksConfig)(nil).ProtectedChanged(changed); got != nil {
		t.Fatalf("nil config ProtectedChanged = %q, want none", got)
	}
}

func TestFixPushRefusesACommitThatChangesAMigration(t *testing.T) {
	f := protectedPushFixture(t, `{`+oneGate+`,"migrations":"db/migrations"}`)
	bundle := f.round(t, f.expected, pushBranch, func() {
		writeRepoFile(t, f.work, "db/migrations/001.sql", "CREATE TABLE a (id int);\n")
		runnerCommit(t, f.work, "fix")
	})
	mustGit(t, f.work, "checkout", "-q", "-f", "main")
	_, err := FixPush(context.Background(), f.input(bundle))
	wantRefusal(t, err, FixPushProtectedPath)
	if !strings.Contains(err.Error(), "db/migrations/001.sql") || f.originHead(t) != f.expected {
		t.Fatalf("err = %v, origin at %s; want the migration named and nothing pushed", err, f.originHead(t))
	}
}

func TestCheckRepairableRefusesABranchThatChangesAMigration(t *testing.T) {
	repo := initRepo(t)
	commitChecksFile(t, repo, `{`+oneGate+`,"migrations":"db/migrations"}`)
	base := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	mustGit(t, repo, "checkout", "-q", "-b", "wingman/x")
	writeRepoFile(t, repo, "db/migrations/001.sql", "CREATE TABLE a (id int);\n")
	mustGit(t, repo, "add", ".")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "branch")
	raw, err := json.Marshal(Summary{NeedsOwner: true})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = CheckRepairable(t.Context(), CheckRepairableInput{Reported: "test", Output: "--- FAIL: TestX\n",
		Summary: string(raw), Repo: repo, Base: base, Branch: "wingman/x"})
	if err == nil || !strings.Contains(err.Error(), "a migration") {
		t.Fatalf("CheckRepairable = %v, want the branch refused naming a migration", err)
	}
}

// protectedPushFixture is a checkout on main, whose checks file is mainConfig,
// and a pull request branch whose own copy no longer protects anything.
func protectedPushFixture(t *testing.T, mainConfig string) pushFixture {
	t.Helper()
	f := newPushFixture(t)
	mustGit(t, f.work, "checkout", "-q", "-b", "main")
	writeRepoFile(t, f.work, "infra/main.tf", "resource {}\n")
	writeRepoFile(t, f.work, ChecksConfigPath, mainConfig)
	commitAs(t, f.work, "the owner", "owner@example.com", "checks")
	mustGit(t, f.work, "checkout", "-q", "-B", pushBranch)
	writeRepoFile(t, f.work, ChecksConfigPath, `{ `+oneGate+`}`)
	commitAs(t, f.work, "the owner", "owner@example.com", "unprotect")
	f.expected = rev(t, f.work, "HEAD")
	mustGit(t, f.work, "push", "-q", "--force", "origin", pushBranch)
	return f
}

func TestFixPushRefusesACommitThatChangesAProtectedPath(t *testing.T) {
	remove := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(dir, "infra")); err != nil {
			t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name   string
		change func(t *testing.T, dir string)
	}{
		{"adds a file", func(t *testing.T, dir string) { writeRepoFile(t, dir, "infra/new.tf", "x") }},
		{"adds a file git quotes", func(t *testing.T, dir string) { writeRepoFile(t, dir, "infra/caf\u00e9\t\"x\"\n.tf", "x") }},
		{"edits a file", func(t *testing.T, dir string) { writeRepoFile(t, dir, "infra/main.tf", "x") }},
		{"deletes a file", remove},
		{"renames a file out", func(t *testing.T, dir string) { mustGit(t, dir, "mv", "infra/main.tf", "main.tf") }},
		{"renames a file in", func(t *testing.T, dir string) { mustGit(t, dir, "mv", "a.go", "infra/a.go") }},
		{"puts a symlink in its place", func(t *testing.T, dir string) {
			remove(t, dir)
			if err := os.Symlink("elsewhere", filepath.Join(dir, "infra")); err != nil {
				t.Fatal(err)
			}
		}},
		{"puts a submodule in its place", func(t *testing.T, dir string) {
			remove(t, dir)
			sub := filepath.Join(dir, "infra")
			mustGit(t, dir, "init", "-q", sub)
			mustGit(t, sub, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "sub")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := protectedPushFixture(t, `{`+oneGate+`,"protected":["docs","infra/"]}`)
			bundle := f.round(t, f.expected, pushBranch, func() {
				tt.change(t, f.work)
				runnerCommit(t, f.work, "fix")
			})
			if err := os.RemoveAll(filepath.Join(f.work, "infra", ".git")); err != nil {
				t.Fatal(err)
			}
			mustGit(t, f.work, "checkout", "-q", "-f", "main")
			pushes := gitPushes(t)
			_, err := FixPush(context.Background(), f.input(bundle))
			wantRefusal(t, err, FixPushProtectedPath)
			if !strings.Contains(err.Error(), `["infra"]`) {
				t.Errorf("err = %v, want it naming infra alone", err)
			}
			if n := pushes(); n != 0 || f.originHead(t) != f.expected {
				t.Fatalf("git push ran %d times and origin is at %s, want nothing pushed", n, f.originHead(t))
			}
		})
	}
}

func TestFixPushOutsideTheProtectedPaths(t *testing.T) {
	const protects = `{` + oneGate + `,"protected":["infra"]}`
	for _, tt := range []struct {
		name, mainConfig string
		file             string
		refused          bool
	}{
		{"a sibling whose name starts the same", protects, "infrastructure/main.tf", false},
		{"a checks file with no list", `{` + oneGate + `}`, "infra/new.tf", false},
		{"a checks file that cannot be read", `{"gates":[]}`, "b.go", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := protectedPushFixture(t, tt.mainConfig)
			bundle := f.round(t, f.expected, pushBranch, func() {
				writeRepoFile(t, f.work, tt.file, "x")
				runnerCommit(t, f.work, "fix")
			})
			mustGit(t, f.work, "checkout", "-q", "main")
			_, err := FixPush(context.Background(), f.input(bundle))
			if !tt.refused {
				if err != nil {
					t.Fatalf("FixPush = %v, want the commit pushed", err)
				}
				return
			}
			wantRefusal(t, err, FixPushProtectedPath)
			if !strings.Contains(err.Error(), "could not be read") || f.originHead(t) != f.expected {
				t.Fatalf("err = %v, origin at %s; want an unread list and nothing pushed", err, f.originHead(t))
			}
		})
	}
}

// ignoredSubmodule makes main record a submodule at infra that .gitmodules tells
// git diff to leave out, and returns a commit on it that moves the submodule.
func ignoredSubmodule(t *testing.T, repo, branch string) (base string) {
	t.Helper()
	pin := func(sha string) {
		mustGit(t, repo, "update-index", "--add", "--cacheinfo", "160000,"+strings.Repeat(sha, 40)+",infra")
	}
	writeRepoFile(t, repo, ".gitmodules", "[submodule \"infra\"]\n\tpath = infra\n\turl = ./x\n\tignore = all\n")
	mustGit(t, repo, "add", ".gitmodules")
	pin("a")
	mustGit(t, repo, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-qm", "sub")
	base = rev(t, repo, "HEAD")
	mustGit(t, repo, "checkout", "-q", "-b", branch)
	pin("b")
	mustGit(t, repo, "-c", "user.name="+CommitAuthorName, "-c", "user.email="+CommitAuthorEmail, "commit", "-qm", "move")
	mustGit(t, repo, "checkout", "-q", "main")
	return base
}

func TestChangedPathsNameASubmoduleGitIsToldToIgnore(t *testing.T) {
	repo, branch := initRepo(t), BranchName("abc-12", "42-1")
	commitChecksFile(t, repo, `{`+oneGate+`,"protected":["infra"]}`)
	base := ignoredSubmodule(t, repo, branch)
	bundle := filepath.Join(t.TempDir(), bundleName)
	mustGit(t, repo, "bundle", "create", bundle, base+".."+branch)

	_, err := FixPush(context.Background(), FixPushInput{Repo: repo, Bundle: bundle, Branch: branch, Expected: base, Remote: "origin",
		Head: func(context.Context) (FixPushHead, error) { return FixPushHead{Ref: branch, SHA: base}, nil }})
	wantRefusal(t, err, FixPushProtectedPath)

	got, err := Bundle{Path: bundle, Repo: repo, Branch: branch, Base: base, RunID: "42"}.ChangedFiles(context.Background())
	if err != nil || !slices.Equal(got, []string{"infra"}) {
		t.Fatalf("changed files = %q, %v; want the submodule", got, err)
	}
}
