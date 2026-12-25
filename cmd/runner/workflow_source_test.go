package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const sourceAction = "      - id: source\n        uses: $/.github/actions/runner-source\n"

// runnerSourced is what builds or reads forge-wingman's own files.
var runnerSourced = regexp.MustCompile(`\bgo build\b|\./cmd/|models\.json|tools/omp|\bbun install\b`)

// ownSourceWorkflows is every workflow file that builds the runner from its own source: a run's
// and the review's.
func ownSourceWorkflows(t *testing.T) map[string]string {
	t.Helper()
	files := runWorkflows(t)
	files["pr-review.yml"] = readRepoFile(t, ".github", "workflows", "pr-review.yml")
	return files
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
		t.Fatal(err)
	}
}

// realTempDir is a temporary directory as pwd prints it.
func realTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// A ./ step action is read from the workspace, which a caller fills with its own code.
func TestARunTakesItsOwnActionsFromItsOwnSource(t *testing.T) {
	uses := regexp.MustCompile(`(?m)^( +)(?:- )?uses: ([.$])/(\S+)$`)
	for file, yml := range ownSourceWorkflows(t) {
		own := 0
		for _, m := range uses.FindAllStringSubmatch(yml, -1) {
			if strings.HasPrefix(m[3], ".github/workflows/") {
				if m[1] != "    " || m[2] != "." {
					t.Errorf("%s calls %s as %s/, want a job's ./ call", file, m[3], m[2])
				}
				continue
			}
			own++
			if m[2] != "$" {
				t.Errorf("%s takes %s from the workspace", file, m[3])
			}
			readRepoFile(t, m[3], "action.yml")
		}
		if own == 0 {
			t.Errorf("%s uses no action this test can read", file)
		}
		// The runner binary's hash check is only as good as the hash each job passes.
		if binaries, hashed := strings.Count(yml, "uses: $/.github/actions/runner-binary\n"),
			len(regexp.MustCompile(`runner-binary\n        with:\n          sha256: \$\{\{ (?:needs\.ticket\.outputs|inputs)\.runner_sha256 \}\}\n`).FindAllString(yml, -1)); binaries != hashed {
			t.Errorf("%s uses the runner binary %d times and names its checksum %d times", file, binaries, hashed)
		}
	}
}

// Every line that builds or reads forge-wingman's own files names the source, and an empty one
// stops the step, since go build -C "" would build the workspace.
func TestARunReadsItsOwnFilesFromItsOwnSource(t *testing.T) {
	texts := ownSourceWorkflows(t)
	texts["runner-binary"] = readRepoFile(t, ".github", "actions", "runner-binary", "action.yml")
	var workspaceToolchains []string
	sourced := map[string]int{}
	for file, yml := range texts {
		code := workflowComment.ReplaceAllString(yml, "")
		if _, jobs, ok := strings.Cut(code, "\njobs:\n"); ok {
			code = jobs
		}
		if strings.Contains(code, "GITHUB_WORKSPACE") {
			t.Errorf("%s names the workspace", file)
		}
		for _, step := range strings.Split(code, "\n\n") {
			lines := strings.Split(step, "\n")
			for _, line := range lines {
				if version, ok := strings.CutPrefix(strings.TrimSpace(line), "go-version-file: "); ok {
					if version == "go.mod" {
						workspaceToolchains = append(workspaceToolchains, file)
					} else if version != "${{ steps.source.outputs.dir }}/go.mod" {
						t.Errorf("%s takes its Go version from %s", file, version)
					}
				}
			}
			// The shots job builds the target's own web app.
			if !runnerSourced.MatchString(step) || strings.Contains(step, "working-directory: web\n") {
				continue
			}
			sourced[file]++
			if !strings.Contains(step, "${SOURCE:?}") || !strings.Contains(step, "SOURCE: ${{ steps.source.outputs.dir }}") {
				t.Errorf("%s reads forge-wingman's own files without naming its source:\n%s", file, step)
			}
		}
		if file != "runner-binary" && strings.Index(code, sourceAction) > strings.Index(code, "steps.source.outputs.dir") {
			t.Errorf("%s names its source before it is found", file)
		}
	}
	if action := readRepoFile(t, ".github", "actions", "runner-source", "action.yml"); !strings.Contains(action, "outputs:\n  dir:\n") {
		t.Error("runner-source has no dir output, which every step above reads")
	}
	if !slices.Equal(workspaceToolchains, []string{"run.yml"}) || !strings.Contains(workflowJob(t, "run.yml", "check"), "          go-version-file: go.mod\n") {
		t.Errorf("the workspace's go.mod sets the toolchain in %v, want run.yml's check job alone", workspaceToolchains)
	}
	for file, want := range map[string]int{"run.yml": 2, "model.yml": 1, "fix-round.yml": 1, "rebase-repair.yml": 1, "pr-review.yml": 4, "runner-binary": 1} {
		if sourced[file] != want {
			t.Errorf("%s reads its own source in %d steps, want %d", file, sourced[file], want)
		}
		if file != "runner-binary" && !strings.Contains(texts[file], sourceAction) {
			t.Errorf("%s does not find its source with runner-source", file)
		}
	}
}

// requireJQ skips where the runner's own checks run, in an image without jq. CI has it.
func requireJQ(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("jq"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("jq is not installed")
		}
		t.Skip("jq is not installed")
	}
}

func TestTheDefaultModelIsForgeWingmansOwn(t *testing.T) {
	requireJQ(t)
	step := stepText(t, workflowJob(t, "run.yml", "ticket"), "      - id: model\n")
	_, script, _ := strings.Cut(step, "run: |\n")
	workspace, source := t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(workspace, "internal", "runner", "models.json"), `{"default": "the/callers"}`)
	writeTestFile(t, filepath.Join(source, "internal", "runner", "models.json"), `{"default": "our/own"}`)
	for name, tt := range map[string]struct{ input, source, want string }{
		"none dispatched":            {"", source, "model=our/own\n"},
		"one dispatched":             {"a/b", source, "model=a/b\n"},
		"no source":                  {"", "", ""},
		"a source without the model": {"", t.TempDir(), ""},
	} {
		output := filepath.Join(t.TempDir(), "output")
		out, err := runIn(t, workspace, script, "", "INPUT_MODEL="+tt.input, "SOURCE="+tt.source, "GITHUB_OUTPUT="+output)
		if (err == nil) != (tt.want != "") {
			t.Errorf("%s: err = %v: %s", name, err, out)
		}
		if got, _ := os.ReadFile(output); string(got) != tt.want {
			t.Errorf("%s: outputs = %q, want %q", name, got, tt.want)
		}
	}
}

func TestOmpIsInstalledFromForgeWingmansOwnLockfile(t *testing.T) {
	requireJQ(t)
	const manifest = `{"dependencies": {"@oh-my-pi/pi-coding-agent": "1.2.3"}}`
	// The fake installs the version the lockfile beside it names, as bun does.
	const bun = "#!/bin/bash\n[ \"$*\" = \"install --frozen-lockfile\" ] || exit 9\nmkdir -p node_modules/.bin\n" +
		"printf '#!/bin/sh\\necho omp/%s\\n' \"$(cat bun.lock)\" > node_modules/.bin/omp\nchmod +x node_modules/.bin/omp\n"
	for file, job := range map[string]string{"model.yml": "build", "fix-round.yml": "round", "rebase-repair.yml": "repair", "pr-review.yml": "review"} {
		_, script, _ := strings.Cut(stepText(t, workflowJob(t, file, job), "      - name: Install omp\n"), "run: |\n")
		for name, tt := range map[string]struct {
			locked  string
			missing bool
			pass    bool
		}{
			"the pinned version":  {"1.2.3", false, true},
			"another version":     {"9.9.9", false, false},
			"no source directory": {"1.2.3", true, false},
		} {
			t.Run(file+"/"+name, func(t *testing.T) {
				workspace, source, fakes := t.TempDir(), realTempDir(t), t.TempDir()
				writeTestFile(t, filepath.Join(fakes, "bun"), bun)
				for dir, locked := range map[string]string{workspace: "1.2.3", source: tt.locked} {
					writeTestFile(t, filepath.Join(dir, "tools", "omp", "package.json"), manifest)
					writeTestFile(t, filepath.Join(dir, "tools", "omp", "bun.lock"), locked)
				}
				env, path := "SOURCE="+source, filepath.Join(t.TempDir(), "path")
				if tt.missing {
					env = "SOURCE="
				}
				out, err := runIn(t, workspace, script, fakes, env, "GITHUB_PATH="+path)
				if (err == nil) != tt.pass {
					t.Fatalf("err = %v, want pass %v: %s", err, tt.pass, out)
				}
				if _, err := os.Stat(filepath.Join(workspace, "tools", "omp", "node_modules")); err == nil {
					t.Error("omp was installed from the workspace")
				}
				if got, _ := os.ReadFile(path); tt.pass && string(got) != filepath.Join(source, "tools", "omp", "node_modules", ".bin")+"\n" {
					t.Errorf("GITHUB_PATH = %q", got)
				}
			})
		}
	}
}

// The fallback build is of the source the action came with, even when the workspace has the same packages.
func TestTheRunnerBinarysFallbackBuildsTheActionsOwnSource(t *testing.T) {
	action := readRepoFile(t, ".github", "actions", "runner-binary", "action.yml")
	find := probeScript(t, stepText(t, action, "    - id: source\n"))
	_, build, ok := strings.Cut(action, "      run: go build")
	if !ok || strings.Count(action, "    - if: steps.verify.outcome != 'success'\n") != 2 ||
		!strings.Contains(action, "    - id: source\n      if: steps.verify.outcome != 'success'\n") {
		t.Fatal("the fallback is not three steps run when the shared binary was not verified")
	}
	build = "go build" + build
	workspace, root, temp, fakes := t.TempDir(), realTempDir(t), t.TempDir(), t.TempDir()
	writeTestFile(t, filepath.Join(fakes, "go"), "#!/bin/sh\necho \"$@\"\n")
	path := filepath.Join(root, ".github", "actions", "runner-binary")
	writeTestFile(t, filepath.Join(path, "action.yml"), action)
	output := filepath.Join(temp, "output")
	if out, err := runIn(t, workspace, find, fakes, "GITHUB_ACTION_PATH="+path, "GITHUB_OUTPUT="+output); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if got, _ := os.ReadFile(output); string(got) != "dir="+root+"\n" {
		t.Errorf("outputs = %q, want the source %s", got, root)
	}
	if out, err := runIn(t, workspace, find, fakes, "GITHUB_ACTION_PATH="+filepath.Join(root, "gone"), "GITHUB_OUTPUT="+output); err == nil {
		t.Errorf("a source that is not there passed: %s", out)
	}
	out, err := runIn(t, workspace, build, fakes, "SOURCE="+root, "RUNNER_TEMP="+temp)
	if want := "build -C " + root + " -o " + temp + "/runner ./cmd/runner\n"; err != nil || out != want {
		t.Errorf("ran go %q (%v), want %q", out, err, want)
	}
	if out, err := runIn(t, workspace, build, fakes, "SOURCE=", "RUNNER_TEMP="+temp); err == nil {
		t.Errorf("an empty source built the workspace: %s", out)
	}
}

// The shared binary is used only when it matches the checksum the ticket job reported.
func TestTheRunnerBinaryIsUsedOnlyWhenItsChecksumMatches(t *testing.T) {
	action := readRepoFile(t, ".github", "actions", "runner-binary", "action.yml")
	verify := probeScript(t, stepText(t, action, "    - id: verify\n"))
	sum := sha256.Sum256([]byte("built"))
	want := hex.EncodeToString(sum[:])
	for name, tt := range map[string]struct {
		binary, sha256 string
		pass           bool
	}{
		"the binary the ticket job built": {"built", want, true},
		"another binary":                  {"swapped", want, false},
		"no checksum":                     {"built", "", false},
	} {
		temp := t.TempDir()
		writeTestFile(t, filepath.Join(temp, "runner"), tt.binary)
		if out, err := runIn(t, temp, verify, "", "RUNNER_TEMP="+temp, "SHA256="+tt.sha256); (err == nil) != tt.pass {
			t.Errorf("%s: err = %v, want pass %v: %s", name, err, tt.pass, out)
		}
	}
}
