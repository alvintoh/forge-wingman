package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/dispatcher"
	"github.com/alvintoh/forge-wingman/internal/runner"
)

const (
	// mainGateTimeout bounds every read of main's gate together.
	mainGateTimeout = 30 * time.Second
	mainBranch      = "main"
	// mainBranchRef is the branch's full name, so a tag called main is never read.
	mainBranchRef = "refs/heads/" + mainBranch
)

// The reasons main's gate holds a merge.
const (
	protectedPathReason       = "protected-path"
	filesUnreadReason         = "files-unread"
	checksConfigInvalidReason = "checks-config-invalid"
	checksConfigUnreadReason  = "checks-config-unread"
	rulesUnreadReason         = "rules-unread"
	checksNotRequiredReason   = "checks-not-required"
	baseNotMainReason         = "base-not-main"
)

// mainGate is what main's checks file and rules say about merging a pull
// request. The zero gate holds nothing.
type mainGate struct {
	// Checks are the checks a merge waits for.
	Checks []string
	// Protected are the protected entries, the files under .github/ and the
	// migrations that wait which the pull request changes.
	Protected []string
	// ProtectedUnread is set when what it changes of them is not all known.
	ProtectedUnread bool
	// Changed are the files the pull request changes, a renamed one under both its
	// names, and empty when they are not all known, which is itself a hold.
	Changed []string
	// Holds are what holds the merge, the first of them giving the reason.
	Holds []mergeNote
}

func (m *mainGate) hold(reason, words string, err error) {
	n := mergeNote{Reason: reason, Words: words}
	if err != nil {
		n.Detail = err.Error()
	}
	m.Holds = append(m.Holds, n)
}

// apply is note once main's gate has held it. A note that already holds keeps its
// reason, and the gate's words follow its own.
func (m mainGate) apply(note mergeNote, autoMergeRequested bool) mergeNote {
	if len(m.Holds) == 0 {
		if note.Requested {
			note.Checks = m.Checks
		}
		return note
	}
	holds := m.Holds
	if !note.Requested {
		holds = append([]mergeNote{note}, holds...)
	}
	var words, details []string
	for _, h := range holds {
		words, details = append(words, h.Words), append(details, h.logDetail())
	}
	return mergeNote{Reason: holds[0].Reason, Words: strings.Join(words, "; "), Detail: strings.Join(details, "; "),
		Withdraw: note.Withdraw || autoMergeRequested}
}

// readMainGate reads main's checks file, main's rules and the files pull request
// number changes at head, all within mainGateTimeout. A read that fails is a hold.
func readMainGate(ctx context.Context, gh pullRequests, number, changedFiles int, head string) mainGate {
	ctx, cancel := context.WithTimeout(ctx, mainGateTimeout)
	defer cancel()
	cfg, cfgErr := mainChecksConfig(ctx, gh)
	files, filesErr := gh.files(ctx, number)
	required, rulesErr := dispatcher.GitHub{Endpoint: gh.API, Token: gh.Token, Client: gh.Client}.RequiredChecks(ctx, gh.Repo, mainBranch)

	var m mainGate
	m.judgeFiles(cfg, files, filesErr, changedFiles)
	m.judgeMigrations(ctx, gh, cfg, head)
	switch {
	case errors.Is(cfgErr, runner.ErrChecksConfigInvalid):
		m.hold(checksConfigInvalidReason, "main's `"+runner.ChecksConfigPath+"` is invalid", cfgErr)
	case cfgErr != nil:
		m.hold(checksConfigUnreadReason, "main's `"+runner.ChecksConfigPath+"` could not be read", cfgErr)
	}
	m.ProtectedUnread = m.ProtectedUnread || cfgErr != nil
	switch {
	case rulesErr != nil && !errors.Is(rulesErr, dispatcher.ErrNoRequiredChecks):
		m.hold(rulesUnreadReason, "main's rules could not be read", rulesErr)
	case cfgErr == nil:
		m.judgeRules(cfg, required)
	}
	return m
}

// judgeFiles holds a pull request that changes a path cfg protects, a file under
// .github/ or the checks file itself, or whose files are not all known.
func (m *mainGate) judgeFiles(cfg *runner.ChecksConfig, files []changedFile, err error, want int) {
	if err != nil {
		m.ProtectedUnread = true
		m.hold(filesUnreadReason, "the files it changes could not be read", err)
		return
	}
	listed := map[string]bool{}
	var changed []string
	for _, f := range files {
		listed[f.Name] = true
		changed = append(changed, f.Name)
		if f.Previous != "" {
			changed = append(changed, f.Previous)
		}
	}
	switch {
	case want <= 0:
		m.ProtectedUnread = true
		m.hold(filesUnreadReason, "GitHub did not say how many files it changes", nil)
		return
	case len(listed) < want:
		m.ProtectedUnread = true
		m.hold(filesUnreadReason, fmt.Sprintf("GitHub listed %d of the %d files it changes", len(listed), want), nil)
		return
	}
	m.Changed = changed
	m.Protected = cfg.OwnerPaths(changed)
	if runner.ChangesChecksConfig(changed) && !slices.Contains(m.Protected, runner.ChecksConfigPath) {
		m.Protected = append(m.Protected, runner.ChecksConfigPath)
	}
	protected, githubFiles := runner.SplitOwnerPaths(m.Protected)
	if len(protected) > 0 {
		m.hold(protectedPathReason, "it changes the protected "+plural(len(protected), "path", "paths")+" "+codeList(protected), nil)
	}
	if githubFiles != "" {
		m.hold(protectedPathReason, "it changes "+githubFiles, nil)
	}
}

// judgeRules holds the merge while required, the checks main's rules require,
// lacks one that cfg names, or that MergeChecks does where cfg names none.
func (m *mainGate) judgeRules(cfg *runner.ChecksConfig, required []string) {
	m.Checks = mergeChecks(cfg)
	missing := slices.DeleteFunc(slices.Clone(m.Checks), func(c string) bool { return slices.Contains(required, c) })
	if len(missing) > 0 {
		m.hold(checksNotRequiredReason, "main's rules do not require the "+codeList(missing)+" "+plural(len(missing), "check", "checks"), nil)
	}
}

// mergeChecks is the checks cfg says a merge needs, or the defaults where it
// names none.
func mergeChecks(cfg *runner.ChecksConfig) []string {
	if cfg != nil && len(cfg.MergeChecks) > 0 {
		return cfg.MergeChecks
	}
	return dispatcher.MergeChecks()
}

// mainChecksConfig is main's checks file, judged as LoadChecksConfig judges a
// commit's except that it does not look for the files held_workflows names: nil
// only when a listing of main's files shows there is none.
func mainChecksConfig(ctx context.Context, gh pullRequests) (*runner.ChecksConfig, error) {
	parent, name := path.Split(runner.ChecksConfigPath)
	dir, err := treeEntryAt(ctx, gh, mainBranchRef, path.Clean(parent))
	if err != nil || dir == nil {
		return nil, err
	}
	if dir.Type != "tree" {
		return nil, fmt.Errorf("%w: %s is not a directory", runner.ErrChecksConfigInvalid, dir.Path)
	}
	file, err := treeEntryAt(ctx, gh, dir.SHA, name)
	if err != nil || file == nil {
		return nil, err
	}
	// A symlink is a blob too; only a regular file's mode starts with 100.
	if file.Type != "blob" || !strings.HasPrefix(file.Mode, "100") {
		return nil, fmt.Errorf("%w: %s is not a regular file", runner.ErrChecksConfigInvalid, runner.ChecksConfigPath)
	}
	raw, err := gh.blob(ctx, file.SHA)
	if err != nil {
		return nil, err
	}
	return runner.ParseChecksConfig(raw)
}

// treeEntryAt is the entry called name in the git tree at ref, nil when the tree
// lists none.
func treeEntryAt(ctx context.Context, gh pullRequests, ref, name string) (*treeEntry, error) {
	entries, err := gh.tree(ctx, ref)
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(entries, func(e treeEntry) bool { return e.Path == name })
	if i < 0 {
		return nil, nil
	}
	return &entries[i], nil
}

// checksPass is the clause of a review comment that names the checks a merge
// waits for.
func checksPass(checks []string) string {
	return "the " + codeList(checks) + " " + plural(len(checks), "check passes", "checks pass")
}

// plural is one for a count of one, and many for any other.
func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// codeList is names as code spans, in a sentence's form.
func codeList(names []string) string {
	spans := make([]string, len(names))
	for i, n := range names {
		spans[i] = codeSpan(n)
	}
	if len(spans) < 2 {
		return strings.Join(spans, "")
	}
	last := len(spans) - 1
	return strings.Join(spans[:last], ", ") + " and " + spans[last]
}

// codeSpan is s in a code span no backtick in it can close.
func codeSpan(s string) string {
	run := backtickRun(s)
	if run == 0 {
		return "`" + s + "`"
	}
	fence := strings.Repeat("`", run+1)
	return fence + " " + s + " " + fence
}

// changedFile is one file a pull request changes; Previous is its old path when
// the change renames it.
type changedFile struct {
	Name     string `json:"filename"`
	Previous string `json:"previous_filename"`
}

// files are the files the pull request changes, up to maxFilePages pages. It is
// kept here, in a protected file, because every hold on a changed path trusts it.
func (g pullRequests) files(ctx context.Context, number int) ([]changedFile, error) {
	var all []changedFile
	for page := 1; page <= maxFilePages; page++ {
		var batch []changedFile
		path := fmt.Sprintf("/repos/%s/pulls/%d/files?per_page=%d&page=%d", g.Repo, number, filesPerPage, page)
		if err := g.call(ctx, http.MethodGet, path, "", nil, maxFilesBytes, &batch); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(batch, func(f changedFile) bool { return f.Name == "" }) {
			return nil, fmt.Errorf("GitHub's listing of %s holds a file with no name", path)
		}
		all = append(all, batch...)
		if len(batch) < filesPerPage {
			break
		}
	}
	return all, nil
}
