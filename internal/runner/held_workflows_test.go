package runner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

func TestParseChecksConfigReadsTheHeldWorkflows(t *testing.T) {
	const list = `{"held_workflows":["./.github//workflows/ci.yml",".github/workflows/_deploy-app.v2.yaml"]}`
	cfg, err := ParseChecksConfig([]byte(list))
	if want := []string{".github/workflows/ci.yml", ".github/workflows/_deploy-app.v2.yaml"}; err != nil || !slices.Equal(cfg.HeldWorkflows, want) {
		t.Fatalf("cfg = %+v, %v; want the held workflows %q", cfg, err, want)
	}

	most := make([]string, 50)
	for i := range most {
		most[i] = ".github/workflows/" + strconv.Itoa(i) + ".yml"
	}
	cfg, err = ParseChecksConfig([]byte(`{"held_workflows":` + jsonList(t, most) + `}`))
	if err != nil || len(cfg.HeldWorkflows) != 50 {
		t.Fatalf("50 held workflows = %+v, %v; want them accepted", cfg, err)
	}

	cfg, err = ParseChecksConfig([]byte(`{"protected":["infra"]}`))
	if err != nil || cfg.HeldWorkflows != nil {
		t.Fatalf("no list = %+v, %v; want nil held workflows", cfg, err)
	}
}

func TestParseChecksConfigRefusesHeldWorkflowsThatWouldHoldNothing(t *testing.T) {
	const ci = `".github/workflows/ci.yml"`
	for name, tt := range map[string]struct{ list, want string }{
		"null":                      {`null`, "1 to 50"},
		"an empty list":             {`[]`, "1 to 50"},
		"51 paths":                  {`[` + strings.Repeat(ci+",", 50) + ci + `]`, "1 to 50"},
		"a string":                  {ci, "held_workflows:"},
		"a path outside":            {`["../ci.yml"]`, "leaves the repository"},
		"a file name alone":         {`["ci.yml"]`, "full path"},
		"another folder":            {`[".github/actions/ci.yml"]`, "full path"},
		"the folder in capitals":    {`[".GitHub/workflows/ci.yml"]`, "full path"},
		"a folder below":            {`[".github/workflows/old/ci.yml"]`, "full path"},
		"the folder itself":         {`[".github/workflows"]`, "full path"},
		"another ending":            {`[".github/workflows/ci.yml.bak"]`, "full path"},
		"an ending in capitals":     {`[".github/workflows/ci.YML"]`, "full path"},
		"a space in the name":       {`[".github/workflows/my ci.yml"]`, "full path"},
		"a letter like another":     {`[".github/workflows/\u0441i.yml"]`, "full path"},
		"a path twice":              {`[` + ci + `,"./.github/workflows/ci.yml"]`, "twice"},
		"a path in two letter case": {`[` + ci + `,".github/workflows/CI.yml"]`, "twice"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ParseChecksConfig([]byte(`{"held_workflows":` + tt.list + `}`))
			if !errors.Is(err, ErrChecksConfigInvalid) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want checks-config-invalid naming %q", err, tt.want)
			}
		})
	}
}

func TestLoadChecksConfigRefusesAHeldWorkflowTheCommitDoesNotHold(t *testing.T) {
	repo := initRepo(t)
	writeRepoFile(t, repo, ".github/workflows/ci.yml", "name: ci\n")
	writeRepoFile(t, repo, ".github/workflows/folder.yml/x", "x\n")
	if err := os.Symlink("ci.yml", filepath.Join(repo, ".github", "workflows", "link.yml")); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", ".github")
	// Only the commit counts, so a file the work tree alone holds is absent.
	writeRepoFile(t, repo, ".github/workflows/uncommitted.yml", "name: x\n")

	commitChecksFile(t, repo, `{"held_workflows":[".github/workflows/ci.yml"]}`)
	cfg, err := LoadChecksConfig(context.Background(), repo)
	if err != nil || !slices.Equal(cfg.HeldWorkflows, []string{".github/workflows/ci.yml"}) {
		t.Fatalf("cfg = %+v, %v; want ci.yml held", cfg, err)
	}
	for _, name := range []string{"ci.yaml", "CI.yml", "folder.yml", "link.yml", "uncommitted.yml"} {
		commitChecksFile(t, repo, `{"held_workflows":[".github/workflows/ci.yml",".github/workflows/`+name+`"]}`)
		if _, err := LoadChecksConfig(context.Background(), repo); !errors.Is(err, ErrChecksConfigInvalid) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: err = %v, want checks-config-invalid naming it", name, err)
		}
	}
}

// A listing git fails is a fault to retry, not a fault of the file.
func TestLoadChecksConfigReportsAFailedListingOfTheHeldWorkflows(t *testing.T) {
	const content = `{"held_workflows":[".github/workflows/ci.yml"]}`
	fakeChecksGit(t, `case "$*" in *"ls-tree -z"*) echo boom >&2; exit 1;; *ls-tree*checks.json) echo .wingman/checks.json;; *ls-tree*) echo 040000 tree 1 .wingman;; `+
		`*"cat-file -t"*) echo blob;; *"cat-file -s"*) echo 10;; *) printf '%s' '`+content+`';; esac`+"\n")
	_, err := LoadChecksConfig(context.Background(), t.TempDir())
	if err == nil || errors.Is(err, ErrChecksConfigInvalid) || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want git's failure and not checks-config-invalid", err)
	}
}
