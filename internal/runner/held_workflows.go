package runner

import (
	"context"
	"encoding/json"
	"fmt"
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
