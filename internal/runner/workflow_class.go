package runner

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"go.yaml.in/yaml/v4"
)

const (
	compositeActionsDir = ".github/actions"
	// maxWorkflowBytes and maxWorkflowDepth bound the files the classifier reads.
	// Past either, the edit is unclassified.
	maxWorkflowBytes = 256 << 10
	maxWorkflowDepth = 20
	// regularFileMode is git's mode for a file that is neither executable nor a link.
	regularFileMode = "100644"
	// absentFileMode is git's mode for the missing side of a new or deleted file.
	absentFileMode = "000000"
)

// WorkflowClass names what an edit to a workflow file touches. Only
// WorkflowOrdinary may go ahead without the owner.
type WorkflowClass string

// The classes of an edit to a workflow file.
const (
	// WorkflowPermissions is a token given a permission it did not have.
	WorkflowPermissions WorkflowClass = "permissions"
	// WorkflowSecrets is a secret the file did not name, or a key sent to code from
	// another repository.
	WorkflowSecrets WorkflowClass = "secrets"
	// WorkflowCloudSignIn is a new way to sign in to a cloud, or another identity.
	WorkflowCloudSignIn WorkflowClass = "cloud-sign-in"
	// WorkflowEnvironment is a change to the environment a job runs in.
	WorkflowEnvironment WorkflowClass = "environment"
	// WorkflowPublisher is a new or changed action that publishes something.
	WorkflowPublisher WorkflowClass = "publisher"
	// WorkflowTrigger is a new event, one an outsider can cause that fires more often,
	// or one that fires for more branches.
	WorkflowTrigger WorkflowClass = "trigger"
	// WorkflowRequiredCheck is a change to a job main requires, or may require.
	WorkflowRequiredCheck WorkflowClass = "required-check"
	// WorkflowBranchPower is any edit to a file that a branch or a pull request can
	// run with a write token, a secret or a cloud identity, before anyone reads it.
	WorkflowBranchPower WorkflowClass = "branch-power"
	// WorkflowOutsiderCode is any edit to the jobs of a file where one has power, when
	// an outsider can start the file or it fetches code an outsider wrote.
	WorkflowOutsiderCode WorkflowClass = "outsider-code"
	// WorkflowGuard is a guard taken off or changed: an if that asks who or what started
	// the run, that of a job with power in a workflow another can start, or what kept a
	// checkout from keeping its token.
	WorkflowGuard WorkflowClass = "guard"
	// WorkflowReusable is a call of another workflow, new outside this repository
	// or pointed somewhere else.
	WorkflowReusable WorkflowClass = "reusable-workflow"
	// WorkflowComposite is a change to what a local action that signs in, publishes or
	// checks out code is given, an edit of a local action whose users cannot be told,
	// or of another file beside one.
	WorkflowComposite WorkflowClass = "composite-action"
	// WorkflowFileShape is a file added, removed, renamed, linked or given a mode.
	WorkflowFileShape WorkflowClass = "file-shape"
	// WorkflowAction is a new image, or an action main does not use at that commit.
	WorkflowAction WorkflowClass = "action"
	// WorkflowExpression is a ${{ }} expression that could put someone else's text
	// into a script, or that the classifier cannot follow.
	WorkflowExpression WorkflowClass = "expression"
	// WorkflowSetting is a value no rule allows, such as a runner GitHub does not host.
	WorkflowSetting WorkflowClass = "setting"
	// WorkflowUnclassified is an edit the classifier could not read or place.
	WorkflowUnclassified WorkflowClass = "unclassified"
	// WorkflowOrdinary is an edit that adds no power and weakens no guard.
	WorkflowOrdinary WorkflowClass = "ordinary"
)

// workflowClasses is every class, the one to name first when an edit is in
// several first.
var workflowClasses = []WorkflowClass{
	WorkflowPermissions, WorkflowSecrets, WorkflowCloudSignIn, WorkflowEnvironment, WorkflowPublisher,
	WorkflowTrigger, WorkflowRequiredCheck, WorkflowBranchPower, WorkflowOutsiderCode, WorkflowGuard,
	WorkflowReusable, WorkflowComposite, WorkflowFileShape, WorkflowAction, WorkflowExpression, WorkflowSetting,
	WorkflowUnclassified, WorkflowOrdinary,
}

// firstClass is the class of classes to name. With none, nothing explains the
// edit, so it is unclassified.
func firstClass(classes ...WorkflowClass) WorkflowClass {
	if len(classes) == 0 {
		return WorkflowUnclassified
	}
	return slices.MinFunc(classes, func(a, b WorkflowClass) int {
		return slices.Index(workflowClasses, a) - slices.Index(workflowClasses, b)
	})
}

// workflowVersion is one side of an edit: git's mode for the file and its bytes.
type workflowVersion struct {
	Mode    string
	Content []byte
}

// repoFacts is what a caller knows about the repository an edit is in. The
// zero value knows nothing, which holds more edits.
type repoFacts struct {
	// Required is the check names main's rules require. With none, every job may
	// be required.
	Required []string
	// KeysOnMainOnly reports that every environment, secret and cloud identity is
	// refused to a run that is not on main.
	KeysOnMainOnly bool
	// Actions is every action, with its version, that main's workflows use.
	Actions []string
	// Secrets is every secret main's workflows name, and Environments every
	// environment.
	Secrets, Environments []string
	// Files is every workflow and every local action's file, by path, as they are
	// with the whole change made.
	Files map[string][]byte
	// CalledHere is every workflow, by path, that no other repository calls. Files
	// cannot show that one does, so a workflow not named here may be called by any.
	CalledHere []string
}

// classifyWorkflowEdit names what the edit of the file at p from before to after
// touches. The edit is WorkflowOrdinary only when every difference is one a rule
// allows. These never are: a new or wider permission; a cloud sign-in; a secret main
// does not name, or all of them; a publisher; a new trigger; an outsider's way to a
// job with power; an if that asks who or what started the run, changed; a required
// check removed, renamed or copied; an action main does not use at that commit; a
// file added, moved or linked; and what is not read. Where a target is read from a
// variable, an output, a matrix or an input, a change to that is a change of the
// target. A called workflow is started by what starts its callers, and by anyone when
// repo does not know them all. The owner accepts these risks in an ordinary edit:
//
//   - A script is not judged, so it can misuse any key its job holds, and in a file
//     only insiders start, outside code is spotted only by a checkout or a common
//     fetch command, and outside text only by a common command that asks for it.
//   - Jobs that only a pull request from this repository can start count as
//     insiders', so whoever can push a branch can reach their keys with its text.
//   - A local action's steps are judged by the jobs here that use it, and a
//     repository elsewhere that uses it gets the edit unseen.
//   - An env may hold the base branch's name, or the head before a push.
//   - A job may move into an environment main uses, and read what is kept there.
//   - A secret main names may reach another script, or an action main uses, in a file
//     no outsider, pull request or caller starts.
//   - A required job may gain steps and reword its scripts and inputs, so its check
//     may test less or pass where it failed. This depends on main's own copy of the
//     checks also running on the edit: whoever lets an ordinary edit through must run
//     it, and must refuse the edit where it cannot.
//   - A job no required check needs may lose an if that asks nothing about the run,
//     its needs or its queue, a deploy's included, and a schedule may run more often.
func classifyWorkflowEdit(p string, before, after workflowVersion, repo repoFacts) WorkflowClass {
	return unlessPanic(func() WorkflowClass { return workflowEditClass(p, before, after, repo) })
}

// unlessPanic is what classify returns, and WorkflowUnclassified when it panics.
func unlessPanic(classify func() WorkflowClass) (class WorkflowClass) {
	defer func() {
		if recover() != nil {
			class = WorkflowUnclassified
		}
	}()
	return classify()
}

func workflowEditClass(p string, before, after workflowVersion, repo repoFacts) WorkflowClass {
	switch {
	case strings.HasPrefix(p, compositeActionsDir+"/"):
		if before.Mode != regularFileMode || after.Mode != regularFileMode {
			return WorkflowFileShape
		}
		return localActionClass(p, before.Content, after.Content, repo)
	case path.Dir(p) != workflowsDir || path.Ext(p) != ".yml" && path.Ext(p) != ".yaml":
		return WorkflowUnclassified
	case before.Mode != regularFileMode || after.Mode != regularFileMode:
		return WorkflowFileShape
	}
	old, err := parseWorkflow(before.Content)
	if err != nil {
		return WorkflowUnclassified
	}
	edited, err := parseWorkflow(after.Content)
	if err != nil {
		return WorkflowUnclassified
	}
	if sameNode(old.root, edited.root) {
		// Only comments, quotes or layout changed.
		return WorkflowOrdinary
	}
	old.callers = repo.callersOf(p)
	edited.callers = old.callers
	classes := diffWorkflow(old, edited, repo)
	if value(old.top["name"]) != value(edited.top["name"]) && repo.followed(p, value(old.top["name"]), value(edited.top["name"])) {
		classes = append(classes, WorkflowTrigger)
	}
	if edited.givesABranchPower(repo.KeysOnMainOnly) {
		classes = append(classes, WorkflowBranchPower)
	}
	return namedClass(classes, repo)
}

// namedClass is the class of classes to name for an edit in repo.
func namedClass(classes []WorkflowClass, repo repoFacts) WorkflowClass {
	if len(repo.Required) == 0 {
		// Every job counts as required, so a reason of the edit's own comes first.
		known := slices.DeleteFunc(slices.Clone(classes), func(c WorkflowClass) bool {
			return c == WorkflowRequiredCheck || c == WorkflowOrdinary
		})
		if len(known) > 0 {
			classes = known
		}
	}
	return firstClass(classes...)
}

// yamlFields is a mapping's values by key.
type yamlFields map[string]*yaml.Node

// workflowJob is one job, its steps nil when it calls another workflow.
type workflowJob struct {
	fields yamlFields
	steps  []yamlFields
}

type workflow struct {
	root *yaml.Node
	top  yamlFields
	jobs map[string]workflowJob
	// callers is what calls it, nil when that is not known.
	callers *callers
}

// The keys a workflow, a job and a step may have. Any other makes the file
// unclassified, changed or not.
var (
	workflowKeys = []string{"name", "run-name", "on", "permissions", "env", "defaults", "concurrency", "jobs"}
	jobKeys      = []string{
		"name", "runs-on", "permissions", "needs", "if", "outputs", "strategy", "concurrency", "defaults", "env",
		"timeout-minutes", "continue-on-error", "container", "services", "steps", "environment", "uses", "with", "secrets",
	}
	stepKeys = []string{
		"id", "if", "name", "uses", "run", "working-directory", "shell", "with", "env", "continue-on-error", "timeout-minutes",
	}
)

// parseWorkflow reads b as a workflow, refusing every form that another YAML
// reader might read differently.
func parseWorkflow(b []byte) (workflow, error) {
	root, err := parseYAML(b)
	if err != nil {
		return workflow{}, err
	}
	w := workflow{root: root, jobs: map[string]workflowJob{}}
	if w.top, err = fieldsOf(w.root, workflowKeys); err != nil {
		return workflow{}, err
	}
	jobs, err := fieldsOf(w.top["jobs"], nil)
	if err != nil {
		return workflow{}, err
	}
	for id, n := range jobs {
		if !jobID.MatchString(id) {
			return workflow{}, errors.New("a job's id is not one GitHub allows")
		}
		job, err := parseJob(n)
		if err != nil {
			return workflow{}, err
		}
		w.jobs[id] = job
	}
	return w, checkExpressions(root)
}

// parseYAML reads b as one document of plain mappings, lists and values.
func parseYAML(b []byte) (*yaml.Node, error) {
	if len(b) > maxWorkflowBytes {
		return nil, fmt.Errorf("the file is over %d bytes", maxWorkflowBytes)
	}
	if bytes.ContainsFunc(b, ambiguousRune) {
		return nil, errors.New("the file holds a character YAML readers disagree on")
	}
	for line := range bytes.Lines(b) {
		if bytes.HasPrefix(line, []byte("%")) {
			return nil, errors.New("the file holds a directive")
		}
	}
	// Load fails unless the file is UTF-8 and exactly one document.
	var doc yaml.Node
	if err := yaml.Load(b, &doc); err != nil {
		return nil, err
	}
	return doc.Content[0], checkNode(doc.Content[0], 0)
}

var jobID = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

func parseJob(n *yaml.Node) (workflowJob, error) {
	fields, err := fieldsOf(n, jobKeys)
	if err != nil {
		return workflowJob{}, err
	}
	if err := checkIf(fields["if"]); err != nil {
		return workflowJob{}, err
	}
	job := workflowJob{fields: fields}
	steps := fields["steps"]
	if steps == nil && fields["uses"] != nil {
		return job, nil
	}
	job.steps, err = parseSteps(steps, stepKeys)
	return job, err
}

// parseSteps is the fields of each step in n, refusing a key outside known.
func parseSteps(n *yaml.Node, known []string) ([]yamlFields, error) {
	if n == nil || n.Kind != yaml.SequenceNode {
		return nil, errors.New("a job has no list of steps")
	}
	var steps []yamlFields
	for _, s := range n.Content {
		step, err := fieldsOf(s, known)
		if err != nil {
			return nil, err
		}
		if (step["run"] == nil) == (step["uses"] == nil) {
			return nil, errors.New("a step does not have exactly one of run and uses")
		}
		if err := checkIf(step["if"]); err != nil {
			return nil, err
		}
		steps = append(steps, step)
	}
	return steps, nil
}

// ambiguousRune reports a character that some YAML readers take as a line break
// or as indentation and others do not, or that none allows.
func ambiguousRune(r rune) bool {
	return unicode.IsControl(r) && r != '\n' || r == '\u2028' || r == '\u2029' || r == '\uFEFF'
}

// checkNode refuses anchors, aliases, merge keys, explicit tags, keys that are
// not one scalar, keys that differ only in case, and deep nesting.
func checkNode(n *yaml.Node, depth int) error {
	switch {
	case depth > maxWorkflowDepth:
		return fmt.Errorf("the file nests over %d deep", maxWorkflowDepth)
	case n.Anchor != "":
		// An alias to nothing does not parse, so this refuses every alias too.
		return errors.New("the file uses an anchor or an alias")
	case n.Style&yaml.TaggedStyle != 0 || n.Tag == "!":
		return errors.New("the file uses a tag")
	}
	if n.Kind == yaml.MappingNode {
		seen := map[string]bool{}
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			folded := strings.ToLower(key.Value)
			if key.Kind != yaml.ScalarNode || key.Value == "<<" || seen[folded] {
				return errors.New("the file has a merge, repeated or compound key")
			}
			seen[folded] = true
		}
	}
	for _, c := range n.Content {
		if err := checkNode(c, depth+1); err != nil {
			return err
		}
	}
	return nil
}

// fieldsOf is mapping n's values by key, refusing a key outside known. A nil
// known allows any.
func fieldsOf(n *yaml.Node, known []string) (yamlFields, error) {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil, errors.New("a workflow, its jobs, a job or a step is not a mapping")
	}
	fields := yamlFields{}
	for i := 0; i < len(n.Content); i += 2 {
		key := n.Content[i].Value
		if known != nil && !slices.Contains(known, key) {
			return nil, errors.New("the file has a key the classifier does not know")
		}
		fields[key] = n.Content[i+1]
	}
	return fields, nil
}
