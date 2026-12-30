package runner

import (
	"errors"
	"maps"
	"path"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// The keys a local action, its runs and its steps may have. Any other makes the
// file unclassified.
var (
	actionKeys     = []string{"name", "description", "author", "branding", "inputs", "outputs", "runs"}
	actionRunsKeys = []string{"using", "steps"}
	actionStepKeys = []string{"id", "if", "name", "uses", "run", "working-directory", "shell", "with", "env", "continue-on-error"}
)

// localAction is a composite action's file.
type localAction struct {
	root  *yaml.Node
	top   yamlFields
	steps *yaml.Node
}

// parseAction reads b as a composite action, refusing what parseWorkflow does.
func parseAction(b []byte) (localAction, error) {
	root, err := parseYAML(b)
	if err != nil {
		return localAction{}, err
	}
	a := localAction{root: root}
	if a.top, err = fieldsOf(root, actionKeys); err != nil {
		return localAction{}, err
	}
	runs, err := fieldsOf(a.top["runs"], actionRunsKeys)
	if err != nil {
		return localAction{}, err
	}
	if value(runs["using"]) != "composite" {
		return localAction{}, errors.New("the action is not a composite one")
	}
	a.steps = runs["steps"]
	_, err = parseSteps(a.steps, actionStepKeys)
	return a, err
}

// localActionClass is the class of an edit of the local action at p. Its steps are
// judged as steps of every job that uses it, by the rules for a workflow. It is
// WorkflowComposite when p is another file of an action, or when who uses it cannot
// be told: no file is known to, one that may is not read, or another action does.
func localActionClass(p string, before, after []byte, repo repoFacts) WorkflowClass {
	if base := path.Base(p); base != "action.yml" && base != "action.yaml" {
		return WorkflowComposite
	}
	old, err := parseAction(before)
	if err != nil {
		return WorkflowUnclassified
	}
	edited, err := parseAction(after)
	if err != nil {
		return WorkflowUnclassified
	}
	if sameNode(old.root, edited.root) {
		return WorkflowOrdinary
	}
	dir, used := path.Dir(p), false
	var classes []WorkflowClass
	for name, content := range repo.Files {
		if strings.HasPrefix(name, compositeActionsDir+"/") {
			if name != p && strings.Contains(strings.ToLower(string(content)), strings.ToLower(dir)) {
				return WorkflowComposite
			}
			continue
		}
		w, err := parseWorkflow(content)
		if err != nil {
			return WorkflowComposite
		}
		for id, job := range w.jobs {
			if !slices.ContainsFunc(job.steps, func(step yamlFields) bool { return usesAction(step, dir) }) {
				continue
			}
			used = true
			classes = append(classes, actionInJob(w, id, dir, old, edited, repo)...)
		}
	}
	if !used {
		return WorkflowComposite
	}
	return namedClass(classes, repo)
}

// usesAction reports whether step uses the local action in dir, from this checkout,
// one below it, or by the repository's name.
func usesAction(step yamlFields, dir string) bool {
	uses, _, _ := strings.Cut(strings.ToLower(value(step["uses"])), "@")
	return strings.HasSuffix("/"+strings.Trim(path.Clean(uses), "/"), "/"+strings.ToLower(dir))
}

// actionInJob is the classes of the change from old to edited as a change of job id
// of w, which runs the action's steps after the step that uses it.
func actionInJob(w workflow, id, dir string, old, edited localAction, repo repoFacts) []WorkflowClass {
	with := func(a localAction) workflow {
		job := w.jobs[id]
		steps := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
		inline := workflowJob{fields: maps.Clone(job.fields)}
		own, _ := parseSteps(a.steps, actionStepKeys)
		for i, step := range job.steps {
			inline.steps, steps.Content = append(inline.steps, step), append(steps.Content, job.fields["steps"].Content[i])
			if usesAction(step, dir) {
				inline.steps, steps.Content = append(inline.steps, own...), append(steps.Content, a.steps.Content...)
			}
		}
		inline.fields["steps"] = steps
		out := workflow{root: w.root, top: maps.Clone(w.top), jobs: maps.Clone(w.jobs)}
		out.top["jobs"], out.jobs[id] = a.root, inline
		return out
	}
	was, now := with(old), with(edited)
	classes := diffWorkflow(was, now, repo)
	if now.givesABranchPower(repo.KeysOnMainOnly) {
		classes = append(classes, WorkflowBranchPower)
	}
	held, _ := now.requiredJobs(repo.Required)
	job := now.jobs[id]
	for _, key := range []string{"inputs", "outputs"} {
		before, n := old.top[key], edited.top[key]
		if sameNode(before, n) {
			continue
		}
		if held[id] {
			classes = append(classes, WorkflowRequiredCheck)
		}
		classes = append(classes, dataClass(before, n))
		classes = append(classes, newKeys(keysIn(nil, before), nil, keysIn(mintedBy(job), n), true)...)
		if anyKey(mintedBy(job), before, n) {
			classes = append(classes, WorkflowSecrets)
		}
		for name, field := range mapping(n) {
			// The job may read either in a script.
			if !sameNode(mapping(before)[name], field) && slices.ContainsFunc(scalars(field), func(s string) bool { return slices.ContainsFunc(contexts(s), isOutsider) }) {
				classes = append(classes, WorkflowExpression)
			}
		}
	}
	return classes
}
