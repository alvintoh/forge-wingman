package runner

import (
	"slices"
	"strings"
	"testing"
)

func TestFilterGeneratedDiff(t *testing.T) {
	cfg := &ChecksConfig{Generated: []string{"*_templ.go", "gen"}}
	templ := plain("web/x_templ.go")
	mainFile := plain("main.go")
	unreadableRename := "diff --git a/gen/a.go b/gen/b.go\n" +
		"similarity index 90%\n" +
		"rename from \"gen/a.go\n" +
		"rename to gen/b.go\n" +
		"--- a/gen/a.go\n" +
		"+++ b/gen/b.go\n" +
		"@@ -1 +1 @@\n" +
		"-x\n+y\n"
	unreadablePart := "diff --git garbage\n" +
		"--- \"a/gen/x\n" +
		"+++ \"b/gen/x\n" +
		"@@ -1 +1 @@\n" +
		"-x\n+y\n"
	unreadableMarker := "diff --git a/gen/a.go b/gen/a.go\n" +
		"--- a/gen/a.go\n" +
		"+++ \"b/gen/a.go\n" +
		"@@ -1 +1 @@\n" +
		"-x\n+y\n"
	prefixMismatch := "diff --git a/gen/a.go b/gen/a.go\n" +
		"--- gen/a.go\n" +
		"+++ b/gen/a.go\n" +
		"@@ -1 +1 @@\n" +
		"-x\n+y\n"
	unreadableMoveLine := "diff --git a/gen/a.go b/gen/a.go\n" +
		"similarity index 90%\n" +
		"rename from \"gen/a.go\n" +
		"--- a/gen/a.go\n" +
		"+++ b/gen/a.go\n" +
		"@@ -1 +1 @@\n" +
		"-x\n+y\n"
	namelessPart := "diff --git garbage\n"
	oneSidedRename := "diff --git a/gen/a.go b/gen/b.go\n" +
		"similarity index 90%\n" +
		"rename to gen/b.go\n" +
		"--- a/gen/a.go\n" +
		"+++ b/gen/b.go\n" +
		"@@ -1 +1 @@\n" +
		"-x\n+y\n"
	emptyTargetRename := "diff --git a/a. b/\n" +
		"similarity index 90%\n" +
		"rename from a.\n" +
		"rename to \"\"\n" +
		"--- a/a.\n" +
		"+++ /dev/null\n" +
		"@@ -1 +1 @@\n" +
		"-x\n"
	emptyOldRename := "diff --git a/ b/a.\n" +
		"similarity index 90%\n" +
		"rename from \"\"\n" +
		"rename to a.\n" +
		"--- /dev/null\n" +
		"+++ b/a.\n" +
		"@@ -0,0 +1 @@\n" +
		"+x\n"
	emptyMarkerName := "diff --git garbage\n" +
		"--- a/\n" +
		"+++ b/\n" +
		"@@ -1 +1 @@\n" +
		"-x\n+y\n"
	headerLikeBody := "diff --git a/main.go b/main.go\n" +
		"--- a/main.go\n" +
		"+++ b/main.go\n" +
		"@@ -1 +1 @@\n" +
		"+diff --git a/gen/a.go b/gen/a.go\n" +
		"+--- a/gen/a.go\n" +
		"+++ b/gen/a.go\n"
	for name, tt := range map[string]struct {
		diff        string
		cfg         *ChecksConfig
		wantDiff    string
		wantOmitted []string
	}{
		"a nil config keeps the diff whole":              {templ + mainFile, nil, templ + mainFile, nil},
		"an empty generated list keeps it whole":         {templ + mainFile, &ChecksConfig{}, templ + mainFile, nil},
		"a generated file is left out and the rest kept": {templ + mainFile, cfg, mainFile, []string{"web/x_templ.go"}},
		"an added generated file is left out":            {added("gen/new.go"), cfg, "", []string{"gen/new.go"}},
		"a deleted generated file is left out":           {deleted("web/old_templ.go"), cfg, "", []string{"web/old_templ.go"}},
		"text before the first header is kept":           {"From abc\n" + mainFile, cfg, "From abc\n" + mainFile, nil},
		"a quoted generated name is left out": {
			section(`"a/web/a b_templ.go" "b/web/a b_templ.go"`, `--- "a/web/a b_templ.go"`, `+++ "b/web/a b_templ.go"`),
			cfg, "", []string{"web/a b_templ.go"},
		},
		"a rename whose old and new names are generated":           {renamed("gen/a.go", "gen/b.go"), cfg, "", []string{"gen/b.go"}},
		"a rename out of generated is kept":                        {renamed("gen/a.go", "main.go"), cfg, renamed("gen/a.go", "main.go"), nil},
		"a rename into generated is kept":                          {renamed("main.go", "gen/b.go"), cfg, renamed("main.go", "gen/b.go"), nil},
		"a rename with an unreadable name is kept":                 {unreadableRename, cfg, unreadableRename, nil},
		"a rename with one side unread is kept":                    {oneSidedRename, cfg, oneSidedRename, nil},
		"a rename to an empty name is kept":                        {emptyTargetRename, &ChecksConfig{Generated: []string{"*."}}, emptyTargetRename, nil},
		"a rename from an empty name is kept":                      {emptyOldRename, &ChecksConfig{Generated: []string{"*."}}, emptyOldRename, nil},
		"a part with an empty marker name is kept":                 {emptyMarkerName, &ChecksConfig{Generated: []string{"*."}}, emptyMarkerName, nil},
		"a part whose name cannot be read is kept":                 {unreadablePart, cfg, unreadablePart, nil},
		"a part with no name is kept":                              {namelessPart, cfg, namelessPart, nil},
		"a readable header with an unreadable marker is kept":      {unreadableMarker, cfg, unreadableMarker, nil},
		"a readable header with an unreadable rename line is kept": {unreadableMoveLine, cfg, unreadableMoveLine, nil},
		"a marker without its side prefix is kept":                 {prefixMismatch, cfg, prefixMismatch, nil},
		"an unreadable header falls back to readable markers": {
			section("garbage", "--- a/gen/a.go", "+++ b/gen/a.go"), cfg, "", []string{"gen/a.go"},
		},
		"a body line that looks like a generated header stays": {headerLikeBody, cfg, headerLikeBody, nil},
	} {
		t.Run(name, func(t *testing.T) {
			gotDiff, gotOmitted := FilterGeneratedDiff(tt.diff, tt.cfg)
			if gotDiff != tt.wantDiff || !slices.Equal(gotOmitted, tt.wantOmitted) {
				t.Fatalf("FilterGeneratedDiff = %q, %q, want %q, %q", gotDiff, gotOmitted, tt.wantDiff, tt.wantOmitted)
			}
		})
	}
}

func TestFilterGeneratedDiffKeepsQuotedAndEscapedNames(t *testing.T) {
	cfg := &ChecksConfig{Generated: []string{"*_templ.go"}}
	diff := section(`"a/caf\303\251/x_templ.go" "b/caf\303\251/x_templ.go"`,
		`--- "a/caf\303\251/x_templ.go"`, `+++ "b/caf\303\251/x_templ.go"`)
	got, omitted := FilterGeneratedDiff(diff, cfg)
	if got != "" || !slices.Equal(omitted, []string{"café/x_templ.go"}) {
		t.Fatalf("FilterGeneratedDiff = %q, %q, want the quoted name left out", got, omitted)
	}
	if !strings.Contains(diff, `caf\303\251`) {
		t.Fatal("the fixture lost its octal quote")
	}
}
