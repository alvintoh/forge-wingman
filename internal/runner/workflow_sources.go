package runner

import (
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"
)

// ---- Who starts a workflow another calls ----

// unknownEvent stands for whatever starts a caller that is not known.
const unknownEvent = "?"

// callers is what the workflows that call one, and those that call them, bring to
// it: the events that start them, whether one has a job with power, whether an
// outsider's pull request reaches such a job, and whether one runs an outsider's code.
type callers struct {
	events                      []string
	power, exposed, outsideCode bool
}

var unknownCallers = &callers{events: []string{unknownEvent}, power: true, exposed: true}

// called is what w's callers bring, nothing when no workflow can call it.
func (w workflow) called() callers {
	switch {
	case !w.callable():
		return callers{}
	case w.callers == nil:
		return *unknownCallers
	}
	return *w.callers
}

// events is every event that starts w, its callers' in place of workflow_call: a
// called workflow runs for the event that started its caller.
func (w workflow) events() []string {
	return append(slices.DeleteFunc(slices.Collect(maps.Keys(w.triggers())), func(event string) bool { return event == "workflow_call" }), w.called().events...)
}

// callersOf is the callers of the workflow at p, unknownCallers unless every one of
// them is known: p and each caller that can itself be called is one no other
// repository calls, has a caller here, and every workflow here is read.
func (repo repoFacts) callersOf(p string) *callers {
	files := map[string]workflow{}
	for name, content := range repo.Files {
		if strings.HasPrefix(name, compositeActionsDir+"/") {
			continue
		}
		w, err := parseWorkflow(content)
		if err != nil {
			return unknownCallers
		}
		files[name] = w
	}
	all, found := map[string]bool{}, &callers{}
	for next := []string{p}; len(next) > 0; next = next[1:] {
		if !slices.Contains(repo.CalledHere, next[0]) {
			return unknownCallers
		}
		called := false
		for name, w := range files {
			if !slices.ContainsFunc(slices.Collect(maps.Values(w.jobs)), func(job workflowJob) bool { return usesPath(job.fields, next[0]) }) {
				continue
			}
			called = true
			if all[name] {
				continue
			}
			all[name] = true
			found.events = append(found.events, slices.DeleteFunc(slices.Collect(maps.Keys(w.triggers())), func(event string) bool { return event == "workflow_call" })...)
			if w.callable() {
				next = append(next, name)
			}
		}
		if !called {
			return unknownCallers
		}
	}
	if len(found.events) == 0 {
		// They only call each other.
		return unknownCallers
	}
	for name := range all {
		w := files[name]
		w.callers = &callers{events: found.events}
		for id, job := range w.jobs {
			found.outsideCode = found.outsideCode || w.runsOutsiderCode(job)
			if w.hasPower(job) {
				found.power = true
				found.exposed = found.exposed || !w.sameRepoOnly(id, map[string]bool{})
			}
		}
	}
	return found
}

// usesPath reports whether fields uses the file or directory at p: from this
// checkout, one below it, or by a repository's name.
func usesPath(fields yamlFields, p string) bool {
	uses, _, _ := strings.Cut(strings.ToLower(value(fields["uses"])), "@")
	return strings.HasSuffix("/"+strings.Trim(path.Clean(uses), "/"), "/"+strings.ToLower(p))
}

// followed reports whether a workflow_run here may name the workflow at p by one of
// names, which GitHub takes to be p when it has none.
func (repo repoFacts) followed(p string, names ...string) bool {
	for name, content := range repo.Files {
		if strings.HasPrefix(name, compositeActionsDir+"/") {
			continue
		}
		w, err := parseWorkflow(content)
		if err != nil {
			return true
		}
		for _, follows := range scalars(mapping(w.triggers()["workflow_run"])["workflows"]) {
			if strings.ContainsAny(follows, "*?[+!") || slices.ContainsFunc(names, func(name string) bool {
				return strings.EqualFold(follows, name) || name == "" && strings.EqualFold(follows, p)
			}) {
				return true
			}
		}
	}
	return repo.Files == nil
}

// ---- Where an input's value comes from ----

// sources collects the text of everything a value in w is made from.
type sources struct {
	w    workflow
	seen map[string]bool
}

// sourcesOf is what the expressions under nodes, in step of job id, take their
// values from, at any distance: a variable at each level that sets it and each script
// that may, an output with the step that makes it, a matrix and an input's default.
// Two edits of a workflow that give the same sources give the nodes the same value,
// as far as the file decides it.
func (w workflow) sourcesOf(id string, step yamlFields, nodes ...*yaml.Node) []string {
	s := sources{w: w, seen: map[string]bool{}}
	for _, n := range nodes {
		s.read(id, step, n)
	}
	return slices.Sorted(maps.Keys(s.seen))
}

// add notes n, found at place, and what it is made from in its turn.
func (s sources) add(place, id string, step yamlFields, n *yaml.Node) {
	if text := place + " = " + nodeText(n); !s.seen[text] {
		s.seen[text] = true
		s.read(id, step, n)
	}
}

func (s sources) read(id string, step yamlFields, n *yaml.Node) {
	for _, text := range scalars(n) {
		for _, ref := range contexts(text) {
			s.follow(id, step, ref)
		}
	}
}

// follow adds what ref names in step of job id. One that ends in "[" may name
// anything of its kind.
func (s sources) follow(id string, step yamlFields, ref string) {
	parts := strings.Split(strings.TrimSuffix(ref, "["), ".")
	named := func(i int, name string) bool {
		return i >= len(parts) || parts[i] == "*" || strings.EqualFold(parts[i], name)
	}
	job := s.w.jobs[id]
	switch parts[0] {
	case "env":
		s.variables(id, step, func(name string) bool { return named(1, name) })
	case "steps":
		for _, other := range job.steps {
			if other["id"] != nil && named(1, value(other["id"])) {
				s.addStep(id, other)
			}
		}
	case "needs":
		for other, job := range s.w.jobs {
			if !named(1, other) {
				continue
			}
			for _, key := range []string{"uses", "with"} {
				s.add(other+" "+key, other, nil, job.fields[key])
			}
			for name, n := range mapping(job.fields["outputs"]) {
				if named(3, name) {
					s.add(other+" output "+name, other, nil, n)
				}
			}
		}
	case "matrix", "strategy":
		s.add(id+" strategy", id, nil, job.fields["strategy"])
	case "inputs":
		s.input(id, parts[1:])
	case "github":
		// github.event.inputs holds a dispatch's.
		if len(parts) < 3 && named(1, "event") {
			s.input(id, nil)
		} else if named(1, "event") && parts[2] == "inputs" {
			s.input(id, parts[3:])
		}
	case "":
		s.input(id, nil)
	}
}

// input adds each event's settings of the input rest starts with, its default among
// them, and notes that it is read. With no name it is any input.
func (s sources) input(id string, rest []string) {
	name := slices.Concat(rest, []string{"*"})[0]
	s.seen[readsInput+name] = true
	for event, on := range s.w.triggers() {
		for other, n := range mapping(mapping(on)["inputs"]) {
			if name == "*" || strings.EqualFold(name, other) {
				s.add(event+" input "+other, id, nil, n)
			}
		}
	}
}

// variables adds each variable match names at every level that sets one for step of
// job id, and each script of the job that may set one for the steps after it.
func (s sources) variables(id string, step yamlFields, match func(string) bool) {
	job := s.w.jobs[id]
	for level, env := range map[string]*yaml.Node{"step": step["env"], id: job.fields["env"], "workflow": s.w.top["env"]} {
		for name, n := range mapping(env) {
			if match(name) {
				s.add(level+" env "+name, id, step, n)
			}
		}
	}
	for _, other := range job.steps {
		if strings.Contains(value(other["run"]), "GITHUB_ENV") {
			s.addStep(id, other)
		}
	}
}

// addStep adds all of step but its name, and the variables its script names.
func (s sources) addStep(id string, step yamlFields) {
	run := value(step["run"])
	place := id + " step " + value(step["id"]) + " " + run
	if s.seen[place] {
		return
	}
	s.seen[place] = true
	for key, n := range step {
		if key != "name" {
			s.add(place+" "+key, id, step, n)
		}
	}
	if run != "" {
		s.variables(id, step, func(name string) bool { return strings.Contains(run, name) })
	}
}

// nodeText is n with nothing but its values, two nodes alike exactly when sameNode.
func nodeText(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString(n.Tag + strconv.Quote(n.Value) + "(")
	for _, c := range n.Content {
		b.WriteString(nodeText(c))
	}
	return b.String() + ")"
}

// readsInput starts the note sources makes of an input's name.
const readsInput = "input "

// inputDecides reports whether the input name of the workflow uses names may decide
// what that workflow may do: where it publishes, who it signs in as, its environment,
// the code it checks out, the machine it runs on, the same in a workflow it
// calls, or, where an if names it, whether a job or a step runs. One that is not read here may do any of it.
func (repo repoFacts) inputDecides(uses, name string) bool {
	return repo.decidesAt(uses, name, 0)
}

// maxCallDepth is how many calls inside calls are followed.
const maxCallDepth = 4

func (repo repoFacts) decidesAt(uses, name string, depth int) bool {
	if depth > maxCallDepth {
		return true
	}
	for p, content := range repo.Files {
		if !localUse(uses) || !usesPath(yamlFields{"uses": {Value: uses}}, p) {
			continue
		}
		w, err := parseWorkflow(content)
		if err != nil {
			return true
		}
		s := sources{w: w, seen: map[string]bool{}}
		for id, job := range w.jobs {
			for _, key := range []string{"environment", "runs-on", "container", "services", "strategy"} {
				s.read(id, nil, job.fields[key])
			}
			for other, n := range mapping(job.fields["with"]) {
				if repo.decidesAt(value(job.fields["uses"]), other, depth+1) {
					s.read(id, nil, n)
				}
			}
			s.readIf(id, job.fields["if"])
			for _, step := range job.steps {
				s.readIf(id, step["if"])
				if action := actionOf(step); action == "actions/checkout" || slices.Contains(identityActions, action) || slices.Contains(publisherActions, action) {
					s.read(id, step, step["with"])
				}
			}
		}
		return s.seen[readsInput+strings.ToLower(name)] || s.seen[readsInput+"*"]
	}
	return true
}

// actionHoldsTarget reports whether the local action step uses may sign in, publish,
// check out code or use another local action, by what step gives it. One that is not
// read here may.
func (repo repoFacts) actionHoldsTarget(step yamlFields) bool {
	for p, content := range repo.Files {
		if !strings.HasPrefix(p, compositeActionsDir+"/") || !usesPath(step, path.Dir(p)) {
			continue
		}
		a, err := parseAction(content)
		if err != nil {
			return true
		}
		own, _ := parseSteps(a.steps, actionStepKeys)
		return slices.ContainsFunc(own, func(step yamlFields) bool {
			action := actionOf(step)
			return localUse(value(step["uses"])) || action == "actions/checkout" || slices.Contains(identityActions, action) || slices.Contains(publisherActions, action)
		})
	}
	return true
}

// readIf notes the inputs an if names itself. What its other values are made from is
// not followed: nearly every input reaches some step's output.
func (s sources) readIf(id string, n *yaml.Node) {
	for _, ref := range ifContexts(n) {
		if kind, _, _ := strings.Cut(strings.TrimSuffix(ref, "["), "."); kind == "inputs" || kind == "github" || kind == "" {
			s.follow(id, nil, ref)
		}
	}
}

// checkoutKeys are the inputs that choose what a checkout fetches and where to.
var checkoutKeys = []string{"ref", "repository", "path"}

// indirectClasses is the class of each input that says where a job publishes, who it
// signs in as, which environment it is in or, for a job in held, what it tests, when
// the edit leaves the input as it is and changes what it is made from.
func (d workflowDiff) indirectClasses(held map[string]bool) []WorkflowClass {
	var classes []WorkflowClass
	for id, job := range d.edited.jobs {
		old, had := d.old.jobs[id]
		if !had {
			continue
		}
		moved := func(was, step yamlFields, before, n *yaml.Node, class WorkflowClass) {
			if !slices.Equal(d.old.sourcesOf(id, was, before), d.edited.sourcesOf(id, step, n)) {
				classes = append(classes, class)
			}
		}
		moved(nil, nil, old.fields["environment"], job.fields["environment"], WorkflowEnvironment)
		for name, n := range mapping(job.fields["with"]) {
			if d.repo.inputDecides(value(job.fields["uses"]), name) {
				moved(nil, nil, mapping(old.fields["with"])[name], n, WorkflowReusable)
			}
		}
		publishes := d.edited.hasPower(job) && slices.ContainsFunc(job.steps, func(step yamlFields) bool {
			return slices.Contains(publisherActions, actionOf(step))
		})
		for i, was := range pairSteps(old.steps, job.steps) {
			step := job.steps[i]
			if publishes && d.changesVariable(old, job, was, step) {
				classes = append(classes, WorkflowPublisher)
			}
			action := actionOf(step)
			switch {
			case localUse(value(step["uses"])) && d.repo.actionHoldsTarget(step):
				moved(was, step, was["with"], step["with"], WorkflowComposite)
				if was == nil || !sameNode(was["with"], step["with"]) {
					classes = append(classes, WorkflowComposite)
				}
			case was == nil:
			case action == appTokenAction:
				moved(was, step, was["with"], step["with"], WorkflowPermissions)
			case slices.Contains(identityActions, action):
				moved(was, step, was["with"], step["with"], WorkflowCloudSignIn)
			case slices.Contains(publisherActions, action) && publishes:
				moved(was, step, was["with"], step["with"], WorkflowPublisher)
			case action == "actions/checkout" && held[id]:
				moved(was, step, was["with"], step["with"], WorkflowRequiredCheck)
			}
		}
	}
	return classes
}

// changesVariable reports whether step finds another value than was did in a variable
// its job or the workflow sets. A step that is new had what the job gave.
func (d workflowDiff) changesVariable(old, edited workflowJob, was, step yamlFields) bool {
	before := []yamlFields{mapping(was["env"]), mapping(old.fields["env"]), mapping(d.old.top["env"])}
	now := []yamlFields{mapping(step["env"]), mapping(edited.fields["env"]), mapping(d.edited.top["env"])}
	find := func(levels []yamlFields, name string) *yaml.Node {
		for _, level := range levels {
			for other, n := range level {
				if strings.EqualFold(other, name) {
					return n
				}
			}
		}
		return nil
	}
	for _, level := range slices.Concat(before[1:], now[1:]) {
		for name := range level {
			if !sameNode(find(before, name), find(now, name)) {
				return true
			}
		}
	}
	return false
}

// ---- Text an outsider writes, asked for by a script ----

// asksForText is a command that asks GitHub for the title, the body, a comment or a
// review of an issue or a pull request, which anyone can write on a public
// repository. It is a match on common forms: a script file, another client or a
// name built from parts is not seen.
var asksForText = regexp.MustCompile(`(?i)\bgh\s+issue\s+(view|list|status)\b|\bgh\s+pr\s+(view|list)\b.*\b(comments|reviews|latestReviews|body|title)\b|/(comments|reviews|issues)\b|\b(comments|reviews|reviewThreads|issues?)\s*\(`)

var (
	viewsPull      = regexp.MustCompile(`(?i)\bgh\s+pr\s+view\b`)
	continuedLines = strings.NewReplacer("\\\n", " ")
)

// readsOutsideText reports whether a script of job asks for such text.
func readsOutsideText(job workflowJob) bool {
	return slices.ContainsFunc(job.steps, func(step yamlFields) bool {
		return slices.ContainsFunc(strings.Split(continuedLines.Replace(value(step["run"])), "\n"), func(line string) bool {
			// With no --json it prints the title, the body and the state.
			return asksForText.MatchString(line) || viewsPull.MatchString(line) && !strings.Contains(line, "--json")
		})
	})
}

// takesNewSource reports whether n names a step, a job or a variable that was does not.
func takesNewSource(was, n *yaml.Node) bool {
	refs := func(n *yaml.Node) []string {
		var out []string
		for _, s := range scalars(n) {
			out = append(out, contexts(s)...)
		}
		return out
	}
	have := refs(was)
	return slices.ContainsFunc(refs(n), func(ref string) bool {
		kind, _, _ := strings.Cut(strings.TrimSuffix(ref, "["), ".")
		return !slices.Contains(have, ref) && slices.Contains([]string{"steps", "needs", "env", ""}, kind)
	})
}
