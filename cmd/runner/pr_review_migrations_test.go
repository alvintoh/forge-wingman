package main

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// migrationMain is main naming db/m as its migrations folder, holding onMain there,
// and the reviewed head holding atHead, for a pull request that changes db/m/1.sql.
func migrationMain(onMain, atHead, blob mainReply) map[string]mainReply {
	const trees = "/repos/o/r/git/trees/"
	return mainWith(`{`+oneGate+`,"migrations":"db/m"}`, map[string]mainReply{
		mainTreeURI:                tree(wingmanDir, `{"path":"db","mode":"040000","type":"tree","sha":"mdb"}`),
		trees + "mdb":              tree(`{"path":"m","mode":"040000","type":"tree","sha":"mm"}`),
		trees + "mm":               onMain,
		trees + headSHA:            tree(`{"path":"db","mode":"040000","type":"tree","sha":"hdb"}`),
		trees + "hdb":              tree(`{"path":"m","mode":"040000","type":"tree","sha":"hm"}`),
		trees + "hm":               atHead,
		"/repos/o/r/git/blobs/hb1": blob,
		filesURI:                   changing(changedFile{Name: "db/m/1.sql"}),
	})
}

// TestTheReviewJudgesMigrationsAtTheReviewedHead starts from a pull request that
// opened eligible, as one does before a later push adds the statement.
func TestTheReviewJudgesMigrationsAtTheReviewedHead(t *testing.T) {
	none := tree()
	file := tree(`{"path":"1.sql","mode":"100644","type":"blob","sha":"hb1"}`)
	link := tree(`{"path":"1.sql","mode":"120000","type":"blob","sha":"hb1"}`)
	broken := mainReply{status: http.StatusBadGateway}
	add, drop := mainReply{body: "CREATE TABLE a (id int);\n"}, mainReply{body: "DROP TABLE a;\n"}
	with := func(m map[string]mainReply, uri string, r mainReply) map[string]mainReply {
		m[uri] = r
		return m
	}
	const onMain = "`changes a migration already on the default branch`"
	for name, tt := range map[string]struct {
		main map[string]mainReply
		why  string
	}{
		"only adds":             {migrationMain(none, file, add), ""},
		"gone from both":        {migrationMain(none, none, broken), ""},
		"no folder on main yet": {with(migrationMain(none, file, add), mainTreeURI, tree(wingmanDir)), ""},
		"drops a table":         {migrationMain(none, file, drop), "`DROP TABLE a`"},
		"edits one on main":     {migrationMain(file, file, add), onMain},
		"deletes one on main":   {migrationMain(file, none, broken), onMain},
		"a symlink":             {migrationMain(none, link, add), "`could not be judged: not a regular file`"},
		"an unread file":        {migrationMain(none, file, broken), "`could not be read: "},
		"an unread head":        {migrationMain(none, broken, add), "`could not be read: "},
		"an unread main":        {migrationMain(broken, file, add), "`could not be read: "},
		"cut at the read limit": {migrationMain(none, file, mainReply{body: add.body + strings.Repeat(" ", maxPullBytes) + drop.body}), "`could not be judged: over "},
	} {
		t.Run(name, func(t *testing.T) {
			f := &fakePulls{pull: autoMergeRequested(eligible()), main: tt.main}
			output, logs := ownerPosted(t, f, writeVerdict(t, verdict("clean", "", museModel)))
			if tt.why == "" {
				if !strings.Contains(output, "merge=true\n") || !strings.Contains(output, notWithdrawn) || len(f.labels) != 0 {
					t.Fatalf("output = %q, labels %q; want the merge requested and no label", output, f.labels)
				}
				return
			}
			if !strings.Contains(output, "merge=false\n") || !strings.Contains(output, withdrawn) || !slices.Equal(f.labels, []string{addNeedsOwner}) {
				t.Fatalf("output = %q, labels %q; want the merge withdrawn and the owner's label", output, f.labels)
			}
			if want := "its migration `db/m/1.sql` waits for the owner: " + tt.why; !strings.Contains(f.created[0], want) {
				t.Fatalf("comment = %q, want %q", f.created[0], want)
			}
			if !strings.Contains(logs, "reason="+migrationWaitReason+" ") {
				t.Fatalf("log = %q, want reason %s", logs, migrationWaitReason)
			}
		})
	}
}
