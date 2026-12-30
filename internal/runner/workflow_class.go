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
	// WorkflowPermissions is a token given a permission that can control workflow
	// runs or report a check as passed, one GitHub does not list, or every one.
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
	// WorkflowTrigger is a new event an outsider can cause, or one that fires more often.
	WorkflowTrigger WorkflowClass = "trigger"
	// WorkflowRequiredCheck is a change to a job main requires, or may require.
	WorkflowRequiredCheck WorkflowClass = "required-check"
	// WorkflowBranchPower is any edit to a file that a branch or a pull request can
	// run with a write token, a secret or a cloud identity, before anyone reads it.
	WorkflowBranchPower WorkflowClass = "branch-power"
	// WorkflowOutsiderCode is any edit to the jobs of a file where one has power, when
	// an outsider can start the file or it fetches code an outsider wrote.
	WorkflowOutsiderCode WorkflowClass = "outsider-code"
	// WorkflowGuard is a guard taken off or changed: the if of a job with power that
	// another workflow can start, or what kept a checkout from keeping its token.
	WorkflowGuard WorkflowClass = "guard"
	// WorkflowReusable is a call of another workflow, new outside this repository
	// or pointed somewhere else.
	WorkflowReusable WorkflowClass = "reusable-workflow"
	// WorkflowComposite is an edit under .github/actions.
	WorkflowComposite WorkflowClass = "composite-action"
	// WorkflowFileShape is a file removed, renamed, linked or given a mode.
	WorkflowFileShape WorkflowClass = "file-shape"
	// WorkflowAction is a new action or image, or a version that cannot be shown to
	// be a later release of the same action.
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
}

// classifyWorkflowEdit names what the edit of the file at p from before to after
// touches. The edit is WorkflowOrdinary only when the edited file gives no power to
// a run from an unread branch, and every difference is one a rule allows. In a file
// with power that an outsider can start, no difference in a job is. The owner
// accepts these risks in an ordinary edit: a script is not judged, so it can misuse
// any key its job holds; in a file only insiders start, an outsider's code is
// spotted only by a checkout or a common fetch command; a job's token can gain read
// or write, and with contents it can start other workflows; a secret the file names
// can reach another of its steps or jobs; a job that no required check depends on
// can lose its if, its needs or its queue, a deploy's included; and a workflow can
// start more often.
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
	added := before.Mode == absentFileMode
	switch {
	case strings.HasPrefix(p, compositeActionsDir+"/"):
		return WorkflowComposite
	case path.Dir(p) != workflowsDir || path.Ext(p) != ".yml" && path.Ext(p) != ".yaml":
		return WorkflowUnclassified
	case !added && before.Mode != regularFileMode || after.Mode != regularFileMode:
		return WorkflowFileShape
	}
	var old workflow
	if !added {
		var err error
		if old, err = parseWorkflow(before.Content); err != nil {
			return WorkflowUnclassified
		}
	}
	edited, err := parseWorkflow(after.Content)
	if err != nil {
		return WorkflowUnclassified
	}
	if sameNode(old.root, edited.root) {
		// Only comments, quotes or layout changed.
		return WorkflowOrdinary
	}
	classes := diffWorkflow(old, edited, repo)
	if edited.givesABranchPower(repo.KeysOnMainOnly) {
		classes = append(classes, WorkflowBranchPower)
	}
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
	if len(b) > maxWorkflowBytes {
		return workflow{}, fmt.Errorf("the file is over %d bytes", maxWorkflowBytes)
	}
	if bytes.ContainsFunc(b, ambiguousRune) {
		return workflow{}, errors.New("the file holds a character YAML readers disagree on")
	}
	for line := range bytes.Lines(b) {
		if bytes.HasPrefix(line, []byte("%")) {
			return workflow{}, errors.New("the file holds a directive")
		}
	}
	// Load fails unless the file is UTF-8 and exactly one document.
	var doc yaml.Node
	if err := yaml.Load(b, &doc); err != nil {
		return workflow{}, err
	}
	w := workflow{root: doc.Content[0], jobs: map[string]workflowJob{}}
	if err := checkNode(w.root, 0); err != nil {
		return workflow{}, err
	}
	var err error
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
	return w, nil
}

var jobID = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_-]*$`)

func parseJob(n *yaml.Node) (workflowJob, error) {
	fields, err := fieldsOf(n, jobKeys)
	if err != nil {
		return workflowJob{}, err
	}
	job := workflowJob{fields: fields}
	steps := fields["steps"]
	if steps == nil && fields["uses"] != nil {
		return job, nil
	}
	if steps == nil || steps.Kind != yaml.SequenceNode {
		return workflowJob{}, errors.New("a job has no list of steps")
	}
	for _, s := range steps.Content {
		step, err := fieldsOf(s, stepKeys)
		if err != nil {
			return workflowJob{}, err
		}
		if (step["run"] == nil) == (step["uses"] == nil) {
			return workflowJob{}, errors.New("a step does not have exactly one of run and uses")
		}
		job.steps = append(job.steps, step)
	}
	return job, nil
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
