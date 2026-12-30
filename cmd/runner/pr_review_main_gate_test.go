package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alvintoh/forge-wingman/internal/runner"
	"github.com/alvintoh/forge-wingman/internal/store"
)

const (
	wingmanDir    = `{"path":".wingman","mode":"040000","type":"tree","sha":"d1"}`
	checksBlob    = `{"path":"checks.json","mode":"100644","type":"blob","sha":"b1"}`
	oneGate       = `"gates":[{"name":"make-check","argv":["make","check"]}]`
	protectsInfra = `{` + oneGate + `,"protected":["infra","docs/adr"]}`
	withdrawn     = "disable_auto_merge=true\n"
	notWithdrawn  = "disable_auto_merge=\n"
)

// tree is a git tree's listing holding entries.
func tree(entries ...string) mainReply {
	return mainReply{body: `{"tree":[` + strings.Join(entries, ",") + `],"truncated":false}`}
}

// requiring is main's rules requiring checks.
func requiring(checks ...string) mainReply {
	contexts := make([]map[string]string, len(checks))
	for i, c := range checks {
		contexts[i] = map[string]string{"context": c}
	}
	raw, _ := json.Marshal([]any{map[string]any{"type": "required_status_checks",
		"parameters": map[string]any{"required_status_checks": contexts}}})
	return mainReply{body: string(raw)}
}

// changing is the pull request's file listing holding files.
func changing(files ...changedFile) mainReply {
	raw, _ := json.Marshal(files)
	return mainReply{body: string(raw)}
}

// mainWith is main holding a checks file of content, with more's answers over it.
func mainWith(content string, more map[string]mainReply) map[string]mainReply {
	m := map[string]mainReply{mainTreeURI: tree(wingmanDir), wingmanURI: tree(checksBlob), checksURI: {body: content}}
	maps.Copy(m, more)
	return m
}

// countingFiles is p changing n files.
func countingFiles(p map[string]any, n int) map[string]any {
	p["changed_files"] = n
	return p
}

// eligible is a run's pull request at the reviewed head with the eligible label.
func eligible(labels ...string) map[string]any {
	return openPull("t", "", headSHA, append([]string{autoMergeEligibleLabel}, labels...)...)
}

// draft is p as a draft.
func draft(p map[string]any) map[string]any {
	p["draft"] = true
	return p
}

func TestAMergeWaitsForTheChecksMainNames(t *testing.T) {
	const named = `{` + oneGate + `,"merge_checks":["check","build (ubuntu)"]}`
	for name, tt := range map[string]struct {
		main      map[string]mainReply
		wantMerge string
		want      string
	}{
		"both named checks are required": {mainWith(named, map[string]mainReply{rulesURI: requiring("check", "build (ubuntu)")}), "merge=true",
			"set to merge once the `check` and `build (ubuntu)` checks pass at this head."},
		"one named check is required": {mainWith(`{`+oneGate+`,"merge_checks":["check"]}`, map[string]mainReply{rulesURI: requiring("check")}), "merge=true",
			"set to merge once the `check` check passes at this head."},
		"one of the named checks is not": {mainWith(named, map[string]mainReply{rulesURI: requiring("check", "go", "web")}), "merge=false",
			"waits for the owner: main's rules do not require the `build (ubuntu)` check."},
		"neither named check is": {mainWith(named, nil), "merge=false",
			"waits for the owner: main's rules do not require the `check` and `build (ubuntu)` checks."},
		"a name holding a backtick": {mainWith("{"+oneGate+",\"merge_checks\":[\"a`b\"]}", nil), "merge=false",
			"do not require the `` a`b `` check."},
		"no directory, both defaults required": {nil, "merge=true",
			"set to merge once the `go` and `web` checks pass at this head."},
		"no directory, web not required": {map[string]mainReply{rulesURI: requiring("go")}, "merge=false",
			"main's rules do not require the `web` check."},
		"no file in the directory, go not required": {map[string]mainReply{mainTreeURI: tree(wingmanDir), wingmanURI: tree(), rulesURI: requiring("web")}, "merge=false",
			"main's rules do not require the `go` check."},
		"a file naming none, web not required": {mainWith(`{`+oneGate+`}`, map[string]mainReply{rulesURI: requiring("go")}), "merge=false",
			"main's rules do not require the `web` check."},
		"a file with no gates, both defaults required": {mainWith(`{"protected":["infra"]}`, nil), "merge=true",
			"set to merge once the `go` and `web` checks pass at this head."},
		"rules that require no check": {map[string]mainReply{rulesURI: {body: `[{"type":"deletion"}]`}}, "merge=false",
			"main's rules do not require the `go` and `web` checks."},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: autoMergeRequested(eligible()), main: tt.main}
			output, logs := ownerPosted(t, f, writeVerdict(t, verdict("clean", "", museModel)))
			wantWithdraw := withdrawn
			if tt.wantMerge == "merge=true" {
				wantWithdraw = notWithdrawn
			}
			if !strings.Contains(output, tt.wantMerge+"\n") || !strings.Contains(output, wantWithdraw) {
				t.Fatalf("output = %q, want %s and %q", output, tt.wantMerge, wantWithdraw)
			}
			if !strings.Contains(f.created[0], tt.want) {
				t.Fatalf("comment = %q, want %q", f.created[0], tt.want)
			}
			if held := strings.Contains(logs, "reason="+checksNotRequiredReason); held != (tt.wantMerge == "merge=false") {
				t.Fatalf("log = %q, want the reason only on a hold", logs)
			}
		})
	}
}

func TestAMergeWithoutAReviewNamesTheChecksItWaitsFor(t *testing.T) {
	f := &fakePulls{pull: eligible(), main: mainWith(`{`+oneGate+`,"merge_checks":["check"]}`, map[string]mainReply{rulesURI: requiring("check")})}
	output, _ := ownerPosted(t, f, writeVerdict(t, spentAllowance()))
	if want := "merged without review once the `check` check passes at this head."; !strings.Contains(output, "merge=true\n") || !strings.Contains(f.created[0], want) {
		t.Fatalf("output = %q, comment = %q, want the merge requested and %q", output, f.created[0], want)
	}
}

// The needs-owner label stays on while the checks file is unknown, since what it
// protects is unknown too, and comes off as before when only the rules are.
func TestAReadOfMainThatFailsHoldsTheMerge(t *testing.T) {
	const (
		unread  = "main's `.wingman/checks.json` could not be read."
		invalid = "main's `.wingman/checks.json` is invalid."
		rules   = "main's rules could not be read."
	)
	valid := `{` + oneGate + `}`
	refused, missing := mainReply{status: http.StatusInternalServerError}, mainReply{status: http.StatusNotFound, body: `{"message":"Not Found"}`}
	for name, tt := range map[string]struct {
		main       map[string]mainReply
		want       string
		wantReason string
	}{
		"main's files, refused":           {map[string]mainReply{mainTreeURI: refused}, unread, checksConfigUnreadReason},
		"main's files, 404":               {map[string]mainReply{mainTreeURI: missing}, unread, checksConfigUnreadReason},
		"main's files, cut short":         {map[string]mainReply{mainTreeURI: {body: `{"tree":[],"truncated":true}`}}, unread, checksConfigUnreadReason},
		"main's files, no listing":        {map[string]mainReply{mainTreeURI: {body: `{}`}}, unread, checksConfigUnreadReason},
		"the directory, 404":              {mainWith(valid, map[string]mainReply{wingmanURI: missing}), unread, checksConfigUnreadReason},
		"the file, 404":                   {mainWith(valid, map[string]mainReply{checksURI: missing}), unread, checksConfigUnreadReason},
		"the file holds an invalid field": {mainWith(`{"extra":1}`, nil), invalid, checksConfigInvalidReason},
		"the file is a symlink":           {mainWith(valid, map[string]mainReply{wingmanURI: tree(`{"path":"checks.json","mode":"120000","type":"blob","sha":"b1"}`)}), invalid, checksConfigInvalidReason},
		"the file is a directory":         {mainWith(valid, map[string]mainReply{wingmanURI: tree(`{"path":"checks.json","mode":"040000","type":"tree","sha":"b1"}`)}), invalid, checksConfigInvalidReason},
		"the directory is a symlink":      {mainWith(valid, map[string]mainReply{mainTreeURI: tree(`{"path":".wingman","mode":"120000","type":"blob","sha":"d1"}`)}), invalid, checksConfigInvalidReason},
		"the rules, refused":              {map[string]mainReply{rulesURI: refused}, rules, rulesUnreadReason},
		"the rules, 404":                  {map[string]mainReply{rulesURI: missing}, rules, rulesUnreadReason},
		"both the file and the rules":     {map[string]mainReply{mainTreeURI: refused, rulesURI: refused}, strings.TrimSuffix(unread, ".") + "; " + rules, checksConfigUnreadReason},
		"an unread file and unlike rules": {map[string]mainReply{mainTreeURI: refused, rulesURI: requiring("check")}, "waits for the owner: " + unread, checksConfigUnreadReason},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: autoMergeRequested(eligible(needsOwnerLabel)), main: tt.main}
			output, logs := ownerPosted(t, f, writeVerdict(t, verdict("clean", "", museModel)))
			if !strings.Contains(output, "merge=false\n") || !strings.Contains(output, withdrawn) {
				t.Fatalf("output = %q, want no merge and the request withdrawn", output)
			}
			if !strings.Contains(f.created[0], tt.want) || !strings.Contains(logs, "reason="+tt.wantReason) {
				t.Fatalf("comment = %q, log = %q, want %q and reason %s", f.created[0], logs, tt.want, tt.wantReason)
			}
			if f.statuses[headSHA].State != "success" {
				t.Fatalf("statuses = %+v, want the review's own", f.statuses)
			}
			var wantLabels []string
			if tt.wantReason == rulesUnreadReason {
				wantLabels = []string{removeNeedsOwner}
			}
			if !slices.Equal(f.labels, wantLabels) {
				t.Fatalf("label requests = %q, want %q", f.labels, wantLabels)
			}
		})
	}
}

func TestAProtectedPathHoldsThePullRequestForTheOwner(t *testing.T) {
	clean, high := verdict("clean", "", museModel), verdict("findings", "high: the total is wrong", museModel)
	infra, own := changing(changedFile{Name: "infra/main.tf"}), changing(changedFile{Name: runner.ChecksConfigPath})
	off := func(context.Context) (store.AutoMergeSetting, error) { return store.AutoMergeSetting{}, nil }
	const words = "it changes the protected path `infra`."
	for name, tt := range map[string]struct {
		v          runner.PRVerdict
		settings   autoMergeSettings
		labels     []string
		content    string
		files      mainReply
		wantLabels []string
		want       string
		wantReason string
	}{
		"a clean review":           {clean, switchedOn, nil, protectsInfra, infra, []string{addNeedsOwner}, "owner: " + words, protectedPathReason},
		"a list with no gates":     {clean, switchedOn, nil, `{"protected":["infra"]}`, infra, []string{addNeedsOwner}, "owner: " + words, protectedPathReason},
		"a rename out of the path": {clean, switchedOn, nil, protectsInfra, changing(changedFile{Name: "main.tf", Previous: "infra/main.tf"}), []string{addNeedsOwner}, "owner: " + words, protectedPathReason},
		"a rename into the path":   {clean, switchedOn, nil, protectsInfra, changing(changedFile{Name: "infra/main.tf", Previous: "main.tf"}), []string{addNeedsOwner}, "owner: " + words, protectedPathReason},
		"two entries": {clean, switchedOn, nil, protectsInfra, changing(changedFile{Name: "infra/a"}, changedFile{Name: "docs/adr/1.md"}), []string{addNeedsOwner},
			"it changes the protected paths `infra` and `docs/adr`.", protectedPathReason},
		"the checks file itself":     {clean, switchedOn, nil, `{` + oneGate + `}`, own, []string{addNeedsOwner}, "it changes the protected path `.wingman/checks.json`.", protectedPathReason},
		"an invalid file it repairs": {clean, switchedOn, nil, `{`, own, []string{addNeedsOwner}, "it changes the protected path `.wingman/checks.json`; main's `.wingman/checks.json` is invalid.", protectedPathReason},
		"a high finding":             {high, switchedOn, nil, protectsInfra, infra, []string{addNeedsOwner}, "owner: a finding is graded high; " + words, highFindingReason},
		"no verdict":                 {spentAllowance(), switchedOn, nil, protectsInfra, infra, []string{addNeedsOwner}, "owner: " + words, protectedPathReason},
		"auto-merge switched off":    {clean, off, nil, protectsInfra, infra, []string{addNeedsOwner}, "owner: the owner's auto-merge switch is off; " + words, "switch-off"},
		"a later clean review":       {clean, switchedOn, []string{needsOwnerLabel}, protectsInfra, infra, nil, "owner: " + words, protectedPathReason},
		"a later review with no verdict": {spentAllowance(), switchedOn, []string{needsOwnerLabel}, protectsInfra, infra, nil,
			"this review graded no findings; " + words, needsOwnerHeldReason},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: autoMergeRequested(eligible(tt.labels...)), main: mainWith(tt.content, map[string]mainReply{filesURI: tt.files})}
			getenv := f.start(t)
			var logs bytes.Buffer
			args := []string{"-pr", "7", "-reviewed-sha", headSHA, "-verdict", writeVerdict(t, tt.v), "-context-result", "success"}
			if err := prReviewPostWith(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)), getenv, tt.settings, recordNothing, args); err != nil {
				t.Fatal(err)
			}
			if output := readOutput(t, getenv); !strings.Contains(output, "merge=false\n") || !strings.Contains(output, withdrawn) {
				t.Fatalf("output = %q, want no merge and the request withdrawn", output)
			}
			if !strings.Contains(f.created[0], tt.want) || !strings.Contains(logs.String(), "reason="+tt.wantReason+" ") {
				t.Fatalf("comment = %q, log = %q, want %q and reason %s", f.created[0], logs.String(), tt.want, tt.wantReason)
			}
			if !slices.Equal(f.labels, tt.wantLabels) {
				t.Fatalf("label requests = %q, want %q", f.labels, tt.wantLabels)
			}
		})
	}
}

// A push after the merge was requested adds the change; the review of the new head
// withdraws the request.
func TestAChangeUnderTheGitHubFolderHoldsThePullRequestForTheOwner(t *testing.T) {
	const action = ".github/actions/x/action.yml"
	const words = "it changes a file under `.github/`: `" + action + "`"
	noFile := map[string]mainReply{mainTreeURI: tree()}
	for name, tt := range map[string]struct {
		main  map[string]mainReply
		files mainReply
		want  string
	}{
		"no checks file":         {noFile, changing(changedFile{Name: action}), words + "."},
		"a file protecting none": {mainWith(`{`+oneGate+`}`, nil), changing(changedFile{Name: action}), words + "."},
		"an invalid file":        {mainWith(`{`, nil), changing(changedFile{Name: action}), words + "; main's `.wingman/checks.json` is invalid."},
		"a file GitHub fails to read": {mainWith("", map[string]mainReply{checksURI: {status: http.StatusBadGateway}}), changing(changedFile{Name: action}),
			words + "; main's `.wingman/checks.json` could not be read."},
		"a rename out":          {noFile, changing(changedFile{Name: "action.yml", Previous: action}), words + "."},
		"a rename in":           {noFile, changing(changedFile{Name: action, Previous: "action.yml"}), words + "."},
		"another case":          {noFile, changing(changedFile{Name: ".GitHub/x"}), "it changes a file under `.github/`: `.GitHub/x`."},
		"with a protected path": {mainWith(protectsInfra, nil), changing(changedFile{Name: "infra/a"}, changedFile{Name: action}), "it changes the protected path `infra`; " + words + "."},
	} {
		t.Run(name, func(t *testing.T) {
			main := maps.Clone(tt.main)
			main[filesURI] = tt.files
			f := &fakePulls{pull: autoMergeRequested(eligible()), main: main}
			output, logs := ownerPosted(t, f, writeVerdict(t, verdict("clean", "", museModel)))
			if !strings.Contains(output, "merge=false\n") || !strings.Contains(output, withdrawn) || !slices.Equal(f.labels, []string{addNeedsOwner}) {
				t.Fatalf("output = %q, label requests = %q, want no merge, the request withdrawn and the owner's label", output, f.labels)
			}
			if !strings.Contains(f.created[0], tt.want) || !strings.Contains(logs, "reason="+protectedPathReason+" ") {
				t.Fatalf("comment = %q, log = %q, want %q", f.created[0], logs, tt.want)
			}
		})
	}
}

// migrationMain builds main's gate replies for a repository whose migrations
// folder holds mainFiles on main and headFiles at the reviewed head.
func migrationMain(mainFiles, headFiles, blob mainReply) map[string]mainReply {
	main := mainWith(`{`+oneGate+`,"migrations":"db/migrations"}`, nil)
	main[mainTreeURI] = tree(wingmanDir, `{"path":"db","mode":"040000","type":"tree","sha":"mdb"}`)
	main["/repos/o/r/git/trees/mdb"] = tree(`{"path":"migrations","mode":"040000","type":"tree","sha":"mmig"}`)
	main["/repos/o/r/git/trees/mmig"] = mainFiles
	main["/repos/o/r/git/trees/"+headSHA] = tree(`{"path":"db","mode":"040000","type":"tree","sha":"hdb"}`)
	main["/repos/o/r/git/trees/hdb"] = tree(`{"path":"migrations","mode":"040000","type":"tree","sha":"hmig"}`)
	main["/repos/o/r/git/trees/hmig"] = headFiles
	main["/repos/o/r/git/blobs/hb1"] = blob
	main[filesURI] = changing(changedFile{Name: "db/migrations/001.sql"})
	return main
}

func TestAMigrationThatWaitsHoldsThePullRequestForTheOwner(t *testing.T) {
	const headFile = `{"path":"001.sql","mode":"100644","type":"blob","sha":"hb1"}`
	mainHasFile := tree(`{"path":"001.sql","mode":"100644","type":"blob","sha":"mb1"}`)
	noFiles, headHasFile := tree(), tree(headFile)
	const mig = "db/migrations/001.sql"
	for name, tt := range map[string]struct {
		main       map[string]mainReply
		pull       map[string]any
		wantMerge  string
		wantWithd  string
		wantWords  []string
		wantLabels []string
		wantReason string
	}{
		"dangerous new migration":                          {main: migrationMain(noFiles, headHasFile, mainReply{body: "DROP TABLE users;\n"}), pull: autoMergeRequested(eligible()), wantMerge: "merge=false\n", wantWithd: withdrawn, wantWords: []string{"it changes migration `" + mig + "` — `DROP TABLE users`"}, wantLabels: []string{addNeedsOwner}, wantReason: migrationWaitReason},
		"leading down comment still judged":                {main: migrationMain(noFiles, headHasFile, mainReply{body: "-- Down\nDROP TABLE users;\n"}), pull: autoMergeRequested(eligible()), wantMerge: "merge=false\n", wantWithd: withdrawn, wantWords: []string{"it changes migration `" + mig + "` — `DROP TABLE users`"}, wantLabels: []string{addNeedsOwner}, wantReason: migrationWaitReason},
		"merge delete at the head":                         {main: migrationMain(noFiles, headHasFile, mainReply{body: "MERGE INTO users t USING s ON t.id = s.id WHEN MATCHED THEN DELETE;\n"}), pull: autoMergeRequested(eligible()), wantMerge: "merge=false\n", wantWithd: withdrawn, wantWords: []string{"it changes migration `" + mig + "`"}, wantLabels: []string{addNeedsOwner}, wantReason: migrationWaitReason},
		"safe add-only migration":                          {main: migrationMain(noFiles, headHasFile, mainReply{body: "CREATE TABLE a (id int);\n"}), pull: autoMergeRequested(eligible()), wantMerge: "merge=true\n", wantWithd: notWithdrawn},
		"down section is safe":                             {main: migrationMain(noFiles, headHasFile, mainReply{body: "CREATE TABLE a (id int);\n-- Down\nDROP TABLE a;\n"}), pull: autoMergeRequested(eligible()), wantMerge: "merge=true\n", wantWithd: notWithdrawn},
		"existing migration editable only with owner":      {main: migrationMain(mainHasFile, headHasFile, mainReply{body: "CREATE TABLE a (id int);\nALTER TABLE a ADD COLUMN b text;\n"}), pull: autoMergeRequested(eligible()), wantMerge: "merge=false\n", wantWithd: withdrawn, wantWords: []string{"it changes migration `" + mig + "` — `changes a migration already on the default branch`"}, wantLabels: []string{addNeedsOwner}, wantReason: migrationWaitReason},
		"existing migration deletion waits":                {main: migrationMain(mainHasFile, noFiles, mainReply{}), pull: autoMergeRequested(eligible()), wantMerge: "merge=false\n", wantWithd: withdrawn, wantWords: []string{"it changes migration `" + mig + "` — `changes a migration already on the default branch`"}, wantLabels: []string{addNeedsOwner}, wantReason: migrationWaitReason},
		"existing migration names its dangerous statement": {main: migrationMain(mainHasFile, headHasFile, mainReply{body: "DROP TABLE users;\n"}), pull: autoMergeRequested(eligible()), wantMerge: "merge=false\n", wantWithd: withdrawn, wantWords: []string{"it changes migration `" + mig + "` — `DROP TABLE users`"}, wantLabels: []string{addNeedsOwner}, wantReason: migrationWaitReason},
		"an unreadable blob waits":                         {main: migrationMain(noFiles, headHasFile, mainReply{status: http.StatusBadGateway}), pull: autoMergeRequested(eligible()), wantMerge: "merge=false\n", wantWithd: withdrawn, wantWords: []string{"it changes migration `" + mig + "` — `could not be read:"}, wantLabels: []string{addNeedsOwner}, wantReason: migrationWaitReason},
		"an existing needs owner label is kept":            {main: migrationMain(noFiles, headHasFile, mainReply{body: "DROP TABLE users;\n"}), pull: autoMergeRequested(eligible(needsOwnerLabel)), wantMerge: "merge=false\n", wantWithd: withdrawn, wantWords: []string{"it changes migration `" + mig + "`"}, wantLabels: []string{}, wantReason: migrationWaitReason},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: tt.pull, main: tt.main}
			output, logs := ownerPosted(t, f, writeVerdict(t, verdict("clean", "", museModel)))
			if !strings.Contains(output, tt.wantMerge) || !strings.Contains(output, tt.wantWithd) {
				t.Fatalf("output = %q, want %q and %q", output, tt.wantMerge, tt.wantWithd)
			}
			if !slices.Equal(f.labels, tt.wantLabels) {
				t.Fatalf("label requests = %q, want %q", f.labels, tt.wantLabels)
			}
			for _, want := range tt.wantWords {
				if !strings.Contains(f.created[0], want) {
					t.Fatalf("comment = %q, want %q", f.created[0], want)
				}
			}
			if tt.wantReason != "" && !strings.Contains(logs, "reason="+tt.wantReason+" ") {
				t.Fatalf("log = %q, want reason %s", logs, tt.wantReason)
			}
		})
	}
}

func TestAMigrationReadFailureAtTheHeadHoldsTheMerge(t *testing.T) {
	const headFile = `{"path":"001.sql","mode":"100644","type":"blob","sha":"hb1"}`
	for name, tt := range map[string]struct {
		main func() map[string]mainReply
		want string
	}{
		"head tree fails": {
			main: func() map[string]mainReply {
				m := migrationMain(tree(), tree(headFile), mainReply{body: "CREATE TABLE a (id int);\n"})
				m["/repos/o/r/git/trees/"+headSHA] = mainReply{status: http.StatusBadGateway}
				return m
			},
			want: "could not be read from the branch",
		},
		"main tree fails": {
			main: func() map[string]mainReply {
				m := migrationMain(tree(), tree(headFile), mainReply{body: "CREATE TABLE a (id int);\n"})
				m["/repos/o/r/git/trees/mdb"] = mainReply{status: http.StatusBadGateway}
				return m
			},
			want: "could not be judged",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: autoMergeRequested(eligible()), main: tt.main()}
			output, logs := ownerPosted(t, f, writeVerdict(t, verdict("clean", "", museModel)))
			if !strings.Contains(output, "merge=false\n") || !strings.Contains(output, withdrawn) ||
				!strings.Contains(f.created[0], tt.want) || !strings.Contains(logs, "reason="+migrationWaitReason+" ") {
				t.Fatalf("output = %q, comment = %q, log = %q; want %q", output, f.created[0], logs, tt.want)
			}
		})
	}
}

func TestADraftThatChangesAProtectedPathGetsTheLabel(t *testing.T) {
	f := &fakePulls{pull: draft(eligible()), main: mainWith(protectsInfra, map[string]mainReply{filesURI: changing(changedFile{Name: "infra/main.tf"})})}
	output, _ := ownerPosted(t, f, writeVerdict(t, verdict("clean", "", museModel)))
	if !strings.Contains(output, "merge=false\n") || !slices.Equal(f.labels, []string{addNeedsOwner}) ||
		!strings.Contains(f.created[0], "it changes the protected path `infra`.") {
		t.Fatalf("output = %q, label requests = %q, comment = %q", output, f.labels, f.created[0])
	}
}

func TestAPullRequestWithNoFileCountHoldsTheMerge(t *testing.T) {
	for _, list := range []string{"[]", "null"} {
		f := &fakePulls{pull: countingFiles(autoMergeRequested(eligible(needsOwnerLabel)), 0),
			main: mainWith(protectsInfra, map[string]mainReply{filesURI: {body: list}})}
		output, _ := ownerPosted(t, f, writeVerdict(t, verdict("clean", "", museModel)))
		if !strings.Contains(output, "merge=false\n") || !strings.Contains(output, withdrawn) || len(f.labels) > 0 ||
			!strings.Contains(f.created[0], "GitHub did not say how many files it changes.") {
			t.Fatalf("with %s: output = %q, label requests = %q, comment = %q", list, output, f.labels, f.created[0])
		}
	}
}

func TestAFailedLabelStillNamesTheProtectedPath(t *testing.T) {
	f := &fakePulls{pull: eligible(), labelStatus: http.StatusInternalServerError,
		main: mainWith(protectsInfra, map[string]mainReply{filesURI: changing(changedFile{Name: "infra"})})}
	output, logs := ownerPosted(t, f, writeVerdict(t, verdict("clean", "", museModel)))
	if !strings.Contains(output, "merge=false\n") || !strings.Contains(output, notWithdrawn) || !strings.Contains(logs, "reason="+labelFailedReason) {
		t.Fatalf("output = %q, log = %q, want the failed label as the hold and nothing withdrawn", output, logs)
	}
	if want := "the needs-owner label could not be updated; it changes the protected path `infra`."; !strings.Contains(f.created[0], want) {
		t.Fatalf("comment = %q, want %q", f.created[0], want)
	}
}

// Files that are not all known change no label for what they hold: one there
// stays, and an entry among those listed adds none. A finding graded high adds it
// whatever the files are.
func TestFilesThatAreNotAllKnownHoldTheMerge(t *testing.T) {
	clean := verdict("clean", "", museModel)
	short := changing(changedFile{Name: "infra/main.tf"})
	const (
		shortWords  = "GitHub listed 1 of the 2 files it changes."
		unreadWords = "the files it changes could not be read."
	)
	for name, tt := range map[string]struct {
		v          runner.PRVerdict
		labels     []string
		files      mainReply
		want       string
		wantLabels []string
	}{
		"fewer files, with the label":    {clean, []string{needsOwnerLabel}, short, shortWords, nil},
		"fewer files, without the label": {clean, nil, short, shortWords, nil},
		"a list that cannot be read":     {clean, []string{needsOwnerLabel}, mainReply{status: http.StatusBadGateway}, unreadWords, nil},
		"a file listed twice":            {clean, []string{needsOwnerLabel}, changing(changedFile{Name: "a.go"}, changedFile{Name: "a.go"}), shortWords, nil},
		"a file with no name":            {clean, []string{needsOwnerLabel}, mainReply{body: `[{},{"filename":"a.go"}]`}, unreadWords, nil},
		"fewer files, a high finding":    {verdict("findings", "high: x", museModel), nil, short, shortWords, []string{addNeedsOwner}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: countingFiles(autoMergeRequested(eligible(tt.labels...)), 2),
				main: mainWith(protectsInfra, map[string]mainReply{filesURI: tt.files})}
			output, _ := ownerPosted(t, f, writeVerdict(t, tt.v))
			if !strings.Contains(output, "merge=false\n") || !strings.Contains(output, withdrawn) {
				t.Fatalf("output = %q, want no merge and the request withdrawn", output)
			}
			if !strings.Contains(f.created[0], tt.want) || !slices.Equal(f.labels, tt.wantLabels) {
				t.Fatalf("comment = %q, label requests = %q, want %q and %q", f.created[0], f.labels, tt.want, tt.wantLabels)
			}
		})
	}
}

func TestAProtectedPathOnTheSecondPageIsSeen(t *testing.T) {
	first := make([]changedFile, filesPerPage)
	for i := range first {
		first[i].Name = fmt.Sprintf("web/%d.ts", i)
	}
	for name, tt := range map[string]struct {
		last string
		want string
	}{
		"protected":     {"infra/main.tf", "merge=false\n"},
		"not protected": {"web/last.ts", "merge=true\n"},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: countingFiles(eligible(), filesPerPage+1), main: mainWith(protectsInfra,
				map[string]mainReply{filesURI: changing(first...), filesPage2: changing(changedFile{Name: tt.last})})}
			if output, _ := ownerPosted(t, f, writeVerdict(t, verdict("clean", "", museModel))); !strings.Contains(output, tt.want) {
				t.Fatalf("output = %q, want %q", output, tt.want)
			}
		})
	}
}

// Main is read once for a post, with the step's token, and not at all for a pull
// request its gate does not apply to.
func TestMainIsReadOnceAndOnlyForAnEligiblePullRequestAtTheReviewedHead(t *testing.T) {
	once := []string{checksURI, filesURI, mainTreeURI, rulesURI, wingmanURI}
	slices.Sort(once)
	for name, tt := range map[string]struct {
		pull map[string]any
		want []string
	}{
		"eligible":           {eligible(), once},
		"without the label":  {openPull("t", "", headSHA), nil},
		"at a moved head":    {openPull("t", "", movedSHA, autoMergeEligibleLabel), nil},
		"not a run's branch": {onBranch(eligible(), "feat/owner-work"), nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: tt.pull, main: mainWith(protectsInfra, map[string]mainReply{filesURI: changing(changedFile{Name: "infra/main.tf"})})}
			ownerPosted(t, f, writeVerdict(t, verdict("clean", "", museModel)))
			slices.Sort(f.mainReads)
			if !slices.Equal(f.mainReads, tt.want) {
				t.Fatalf("reads = %q, want %q", f.mainReads, tt.want)
			}
			if tt.want == nil && len(f.labels) > 0 {
				t.Fatalf("label requests = %q, want none", f.labels)
			}
			if i := slices.IndexFunc(f.auth, func(a string) bool { return a != "Bearer gh-token" }); i >= 0 {
				t.Fatalf("request %d carried %q, want the step's token", i, f.auth[i])
			}
		})
	}
}

// Main's rules say nothing about a merge into another branch, which a pull
// request can be moved to while its review runs.
func TestAPullRequestThatLeftMainIsHeld(t *testing.T) {
	for _, base := range []string{"release", ""} {
		p := autoMergeRequested(eligible())
		p["base"] = map[string]string{"sha": baseSHA, "ref": base}
		f := &fakePulls{pull: p}
		out, logs := ownerPosted(t, f, writeVerdict(t, verdict("clean", "", museModel)))
		if !strings.Contains(out, "merge=false\n") || !strings.Contains(out, withdrawn) || !strings.Contains(logs, "reason="+baseNotMainReason) {
			t.Errorf("base %q: output = %q, log = %q, want the merge held and withdrawn", base, out, logs)
		}
	}
}

// slowPull is under the pull request's own window, and is not the gate's to spend.
const slowPull = 20 * time.Second

// hangingMain answers the pull request slowly and a label request at once, and
// never answers a read of main's gate.
type hangingMain struct {
	pull   map[string]any
	labels int
}

func (h *hangingMain) RoundTrip(r *http.Request) (*http.Response, error) {
	body := []byte("[]")
	switch {
	case r.URL.Path == "/repos/o/r/pulls/7":
		time.Sleep(slowPull)
		body, _ = json.Marshal(h.pull)
	case strings.HasPrefix(r.URL.Path, "/repos/o/r/issues/7/labels"):
		h.labels++
	default:
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
}

// Reads of main that never answer end at their own window, as failed reads, and
// leave the label request after them its time.
func TestReadsOfMainEndAtTheirOwnWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := &hangingMain{pull: autoMergeRequested(eligible())}
		gh := pullRequests{Token: "gh-token", Repo: "o/r", Client: &http.Client{Transport: h}}
		ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
		defer cancel()
		started := time.Now()
		g := reviewGrades{graded: true, FindingGrades: runner.FindingGrades{High: 1}}
		note := reviewDecision(ctx, quietLogger(), gh, 7, headSHA, g, switchedOn, 0, "")
		if took := time.Since(started); took != slowPull+mainGateTimeout {
			t.Fatalf("the decision took %s, want %s", took, slowPull+mainGateTimeout)
		}
		if note.Requested || !note.Withdraw || h.labels != 1 {
			t.Fatalf("note = %+v after %d label requests, want a withdrawn hold and one", note, h.labels)
		}
		for _, want := range []string{"the files it changes could not be read", "checks.json` could not be read", "main's rules could not be read"} {
			if !strings.Contains(note.Words, want) {
				t.Errorf("words = %q, want %q", note.Words, want)
			}
		}
	})
}
