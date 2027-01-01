package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
)

// heldWorkflowPattern matches the workflow paths a list may name: a .yml or
// .yaml file directly in workflowsDir with a plain ASCII name. GitHub also runs
// files whose names it refuses, such as one with a space or a leading dot, so a
// workflow outside it is one the list cannot say anything about.
var heldWorkflowPattern = regexp.MustCompile(`^\.github/workflows/[A-Za-z0-9_][A-Za-z0-9._-]*\.ya?ml$`)

// parseHeldWorkflows reads a checks file's held_workflows list, which when
// present holds at least one path, so an empty result always means no list.
func parseHeldWorkflows(raw json.RawMessage) ([]string, error) {
	var entries []string
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, checksConfigErr("held_workflows: %v", err)
	}
	if len(entries) < 1 || len(entries) > maxProtectedPaths {
		return nil, checksConfigErr("held_workflows must hold 1 to %d paths, got %d", maxProtectedPaths, len(entries))
	}
	out := make([]string, 0, len(entries))
	for i, e := range entries {
		clean, err := cleanListedPath(e, maxProtectedPathChars)
		if err != nil {
			return nil, checksConfigErr("held_workflows[%d] %v", i, err)
		}
		if !heldWorkflowPattern.MatchString(clean) {
			return nil, checksConfigErr("held_workflows[%d] %q must be the full path of a .yml or .yaml file directly under %s/, its name in letters, digits, '.', '_' and '-' and starting with none of '.' and '-'",
				i, e, workflowsDir)
		}
		if slices.ContainsFunc(out, func(have string) bool { return strings.EqualFold(have, clean) }) {
			return nil, checksConfigErr("held_workflows holds %q twice, letter case aside", clean)
		}
		out = append(out, clean)
	}
	return out, nil
}

// checkHeldWorkflowsExist refuses a held path that is not a regular file in rev:
// a misspelt one would leave the workflow it means unheld.
func checkHeldWorkflowsExist(ctx context.Context, bin, repo, rev string, held []string) error {
	if len(held) == 0 {
		return nil
	}
	out, err := runGit(ctx, bin, repo, nil, append([]string{"ls-tree", "-z", rev, "--"}, held...)...)
	if err != nil {
		return fmt.Errorf("reading the starting commit's %s: %s", workflowsDir, detail(err))
	}
	files := map[string]bool{}
	for _, entry := range splitNUL(out) {
		meta, name, _ := strings.Cut(entry, "\t")
		files[name] = strings.HasPrefix(meta, "100")
	}
	for _, p := range held {
		if !files[p] {
			return checksConfigErr("held_workflows names %q, which is not a file in the starting commit", p)
		}
	}
	return nil
}

// gitRunner runs git in one repository or worktree.
type gitRunner func(ctx context.Context, args ...string) ([]byte, error)

// calledWorkflow matches a workflow file named as a call takes it from the
// caller's own commit, by "./" or "$/".
var calledWorkflow = regexp.MustCompile(`[.$]/(\.github/workflows/[^\s"'#@,}]+)`)

// allHeldWorkflows is listed and every workflow those files call, at any depth,
// as rev holds them: a held file runs on a push, and would run a branch's own copy
// of what it calls. An empty list holds nothing and returns nil.
func allHeldWorkflows(ctx context.Context, git gitRunner, rev string, listed []string) ([]string, error) {
	if len(listed) == 0 {
		return nil, nil
	}
	out, err := git(ctx, "ls-tree", "-z", rev, "--", workflowsDir+"/")
	if err != nil {
		return nil, fmt.Errorf("reading the starting commit's %s: %s", workflowsDir, detail(err))
	}
	blobs := map[string]string{}
	for _, entry := range splitNUL(out) {
		meta, name, _ := strings.Cut(entry, "\t")
		if f := strings.Fields(meta); len(f) == 3 && f[1] == "blob" {
			blobs[name] = f[2]
		}
	}
	held := slices.Clone(listed)
	for i := 0; i < len(held); i++ {
		// A name no file has is held too, since a branch could add it.
		if blobs[held[i]] == "" {
			continue
		}
		text, err := git(ctx, "cat-file", "blob", blobs[held[i]])
		if err != nil {
			return nil, fmt.Errorf("reading the starting commit's %s: %s", held[i], detail(err))
		}
		for _, call := range calledWorkflow.FindAllStringSubmatch(string(text), -1) {
			if !slices.Contains(held, call[1]) {
				held = append(held, call[1])
			}
		}
	}
	return held, nil
}

// workflowEdit is one path under workflowsDir a diff names, with its mode on each
// side, all zeros where that side has no file.
type workflowEdit struct {
	path, was, is string
}

// mayEditWorkflow reports whether a build may edit the workflow file p where held
// are those it may not: none without a list, and then only one whose name the
// list could have held.
func mayEditWorkflow(held []string, p string) bool {
	return len(held) > 0 && heldWorkflowPattern.MatchString(p) &&
		!slices.ContainsFunc(held, func(h string) bool { return strings.EqualFold(h, p) })
}

// allowed reports whether a build may keep the edit: a file mayEditWorkflow
// accepts, plain on both sides.
func (e workflowEdit) allowed(held []string) bool {
	plain := func(mode string) bool { return mode == "100644" || mode == "000000" }
	return plain(e.was) && plain(e.is) && mayEditWorkflow(held, e.path)
}

// parseWorkflowEdits reads the output of a diff or log run with --raw -z and
// --no-renames.
func parseWorkflowEdits(out []byte) ([]workflowEdit, error) {
	var edits []workflowEdit
	fields := splitNUL(out)
	for i := 0; i < len(fields); i += 2 {
		f := strings.Fields(fields[i])
		if len(f) != 5 || !strings.HasPrefix(f[0], ":") || i+1 == len(fields) {
			return nil, fmt.Errorf("git printed an unreadable change: %q", truncate(fields[i], logErrorLimit))
		}
		edits = append(edits, workflowEdit{path: fields[i+1], was: f[0][1:], is: f[1]})
	}
	return edits, nil
}

// committedWorkflowEdits is every edit under workflowsDir the commits in span
// make, one a later commit undoes included, since every commit is pushed.
func committedWorkflowEdits(ctx context.Context, git gitRunner, span string) ([]workflowEdit, error) {
	// Every commit against each of its parents, a merge that matches one included.
	out, err := git(ctx, "log", "-m", "--full-history", "--format=", "--raw", "-z", "--no-renames", ignoreDirtySubmodules,
		span, "--", workflowsDir)
	if err != nil {
		return nil, err
	}
	return parseWorkflowEdits(out)
}

// refuseWorkflowEdits stops on the edits held does not allow, naming each file.
func refuseWorkflowEdits(edits []workflowEdit, held, secrets []string) error {
	var paths []string
	for _, e := range edits {
		if p := droppedPath(e.path, secrets); !e.allowed(held) && !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}
	if len(paths) == 0 {
		return nil
	}
	return stopWith(OutcomeStopped, StopWorkflowChange, &committedWorkflowsError{paths: paths})
}

// commitSHA is the only form PushesWorkflow takes: git resolves a name to a tag
// before a branch, and the branch's bundle could carry one.
var commitSHA = regexp.MustCompile(`^[0-9a-f]{40}$`)

// PushesWorkflow reports whether the commits from base to head, both full SHAs, edit
// a workflow file that base's checks file lets a build change. An edit it does not
// is a workflow-change stop, and a checks file it cannot use a checks-config-invalid
// one. Without a held_workflows list it reports false whatever the branch holds, and
// GitHub refuses the push.
func PushesWorkflow(ctx context.Context, repo, base, head string) (bool, error) {
	if !commitSHA.MatchString(base) || !commitSHA.MatchString(head) {
		return false, fmt.Errorf("%q and %q must both be full commit SHAs", base, head)
	}
	bin, err := exec.LookPath("git")
	if err != nil {
		return false, fmt.Errorf("finding git: %w", err)
	}
	cfg, err := loadChecksConfig(ctx, repo, base)
	if errors.Is(err, ErrChecksConfigInvalid) {
		return false, stopWith(OutcomeStopped, StopChecksConfigInvalid, err)
	}
	if err != nil {
		return false, err
	}
	if cfg == nil || cfg.HeldWorkflows == nil {
		return false, nil
	}
	git := func(ctx context.Context, args ...string) ([]byte, error) { return runGit(ctx, bin, repo, nil, args...) }
	held, err := allHeldWorkflows(ctx, git, base, cfg.HeldWorkflows)
	if err != nil {
		return false, err
	}
	edits, err := committedWorkflowEdits(ctx, git, base+".."+head)
	if err != nil {
		return false, fmt.Errorf("listing the branch's workflow edits: %s", detail(err))
	}
	return len(edits) > 0, refuseWorkflowEdits(edits, held, nil)
}

// KeptWorkflowsNote is the PR body's lines naming the workflow files in changed,
// the branch's write set, when c lets a build change any: whose copy of ci.yml
// reports checks, and that nothing has run the edit.
func (c *ChecksConfig) KeptWorkflowsNote(changed, checks []string) []string {
	files := slices.DeleteFunc(slices.Clone(changed), func(p string) bool { return !isWorkflowPath(p) })
	if c == nil || c.HeldWorkflows == nil || len(files) == 0 {
		return nil
	}
	const ci = workflowsDir + "/ci.yml"
	_, named := SplitOwnerPaths(files)
	ran := "This repository does not list " + codeSpan(ci) + " in `held_workflows`, so its checks may run this branch's own copy."
	if slices.ContainsFunc(c.HeldWorkflows, func(h string) bool { return strings.EqualFold(h, ci) }) {
		spans := make([]string, len(checks))
		for i, name := range checks {
			spans[i] = codeSpan(name)
		}
		ran = strings.Join(spans, " and ") + " run `main`'s own " + codeSpan(ci) + ", so a pass says nothing about this edit."
	}
	return []string{"", "**Workflow edits kept:** this branch changes " + named + ". " + ran +
		" The edit has not been run: read it before you merge."}
}
