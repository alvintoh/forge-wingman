package runner

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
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
)

// WorkflowClass names what an edit to a workflow file touches. Only
// WorkflowOrdinary may go ahead without the owner.
type WorkflowClass string

// The classes of an edit to a workflow file.
const (
	// WorkflowPermissions is a change to what a job's token may do.
	WorkflowPermissions WorkflowClass = "permissions"
	// WorkflowSecrets is a change that names a secret.
	WorkflowSecrets WorkflowClass = "secrets"
	// WorkflowCloudSignIn is a new way to sign in to a cloud.
	WorkflowCloudSignIn WorkflowClass = "cloud-sign-in"
	// WorkflowEnvironment is a change to the environment a job runs in.
	WorkflowEnvironment WorkflowClass = "environment"
	// WorkflowPublisher is a new action that publishes something.
	WorkflowPublisher WorkflowClass = "publisher"
	// WorkflowTrigger is a change to what starts the workflow.
	WorkflowTrigger WorkflowClass = "trigger"
	// WorkflowReusable is a change to a call of another workflow.
	WorkflowReusable WorkflowClass = "reusable-workflow"
	// WorkflowRequiredCheck is a change to a job main requires, or may require.
	WorkflowRequiredCheck WorkflowClass = "required-check"
	// WorkflowPrivileged is any edit to a file that is not plain: one with a job
	// that has a secret, an environment, more than read access, or no stated limit.
	WorkflowPrivileged WorkflowClass = "privileged-file"
	// WorkflowComposite is an edit under .github/actions.
	WorkflowComposite WorkflowClass = "composite-action"
	// WorkflowFileShape is a file added, removed, renamed, linked or given a mode.
	WorkflowFileShape WorkflowClass = "file-shape"
	// WorkflowRemoved is a job or a step taken away.
	WorkflowRemoved WorkflowClass = "removed"
	// WorkflowAction is a new action, a new input to one, or a version that cannot
	// be shown to be a later release of the same action.
	WorkflowAction WorkflowClass = "action"
	// WorkflowExpression is a changed value that holds a ${{ }} expression.
	WorkflowExpression WorkflowClass = "expression"
	// WorkflowSetting is a change to any other setting that can skip a check or
	// move where a job runs.
	WorkflowSetting WorkflowClass = "setting"
	// WorkflowUnclassified is an edit the classifier could not read or place.
	WorkflowUnclassified WorkflowClass = "unclassified"
	// WorkflowOrdinary is an edit that grants nothing test code lacks.
	WorkflowOrdinary WorkflowClass = "ordinary"
)

// workflowClasses is every class, the one to name first when an edit is in
// several first.
var workflowClasses = []WorkflowClass{
	WorkflowPermissions, WorkflowSecrets, WorkflowCloudSignIn, WorkflowEnvironment, WorkflowPublisher,
	WorkflowTrigger, WorkflowReusable, WorkflowRequiredCheck, WorkflowPrivileged, WorkflowComposite,
	WorkflowFileShape, WorkflowRemoved, WorkflowAction, WorkflowExpression, WorkflowSetting,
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

// classifyWorkflowEdit names what the edit of the file at p from before to after
// touches. It is WorkflowOrdinary only when both versions are plain and every
// difference is one listed here as ordinary.
//
// required is the check names main's rules require, which the caller reads from
// those rules. With none, every job may be required, so each one is held.
func classifyWorkflowEdit(p string, before, after workflowVersion, required []string) WorkflowClass {
	switch {
	case strings.HasPrefix(p, compositeActionsDir+"/"):
		return WorkflowComposite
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
	classes := diffWorkflow(old, edited, required)
	if !old.plain() || !edited.plain() {
		classes = append(classes, WorkflowPrivileged)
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
		job, err := parseJob(n)
		if err != nil {
			return workflow{}, err
		}
		w.jobs[id] = job
	}
	return w, nil
}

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
	case n.Style&yaml.TaggedStyle != 0:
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

// plain reports whether no job of w holds more than CI gives any pull request's
// own code: read access to the repository on a GitHub-hosted runner.
func (w workflow) plain() bool {
	if !plainTriggers(w.top["on"]) || namesSecret(w.root) {
		return false
	}
	for _, job := range w.jobs {
		permissions := job.fields["permissions"]
		if permissions == nil {
			// A job with no permissions of its own has the workflow's. With neither it
			// has the repository's default, which may be write.
			permissions = w.top["permissions"]
		}
		if !plainPermissions(permissions) || !hostedRunner(job.fields["runs-on"]) ||
			job.fields["environment"] != nil || job.fields["secrets"] != nil || job.fields["uses"] != nil {
			return false
		}
	}
	return true
}

func plainTriggers(on *yaml.Node) bool {
	if on == nil {
		return false
	}
	names := []*yaml.Node{on}
	if on.Kind == yaml.SequenceNode {
		names = on.Content
	}
	if on.Kind == yaml.MappingNode {
		names = nil
		for i := 0; i < len(on.Content); i += 2 {
			names = append(names, on.Content[i])
		}
	}
	return len(names) > 0 && !slices.ContainsFunc(names, func(n *yaml.Node) bool {
		return !slices.Contains([]string{"push", "pull_request", "workflow_dispatch"}, n.Value)
	})
}

// plainPermissions reports whether n is a mapping that grants at most reading
// the repository's contents. A key it does not name grants nothing.
func plainPermissions(n *yaml.Node) bool {
	return n != nil && n.Kind == yaml.MappingNode && len(grantsBeyondRead(n)) == 0
}

// grantsBeyondRead is the keys of permissions mapping n that grant more than
// reading contents.
func grantsBeyondRead(n *yaml.Node) []string {
	var keys []string
	for i := 0; i < len(n.Content); i += 2 {
		key, value := n.Content[i].Value, n.Content[i+1].Value
		if value != "none" && (key != "contents" || value != "read") {
			keys = append(keys, key)
		}
	}
	return keys
}

// permissionClass is the class of a change that leaves permissions as n.
func permissionClass(n *yaml.Node) WorkflowClass {
	if n != nil && n.Kind == yaml.MappingNode && slices.Equal(grantsBeyondRead(n), []string{"id-token"}) {
		return WorkflowCloudSignIn
	}
	return WorkflowPermissions
}

var hostedRunnerLabel = regexp.MustCompile(`^ubuntu-(latest|slim|[0-9]{2}\.04(-arm)?)$`)

func hostedRunner(n *yaml.Node) bool {
	return n != nil && hostedRunnerLabel.MatchString(n.Value)
}

func hasExpression(s string) bool { return strings.Contains(s, "${{") }

// namesSecret reports whether an expression anywhere in n names the secrets
// context. Expressions ignore case.
func namesSecret(n *yaml.Node) bool {
	if n == nil {
		return false
	}
	return hasExpression(n.Value) && strings.Contains(strings.ToLower(n.Value), "secrets") ||
		slices.ContainsFunc(n.Content, namesSecret)
}

// sameNode reports whether a and b hold the same values. Comments and quoting
// are not values.
func sameNode(a, b *yaml.Node) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Tag == b.Tag && a.Value == b.Value && slices.EqualFunc(a.Content, b.Content, sameNode)
}

func sameFields(a, b yamlFields) bool { return maps.EqualFunc(a, b, sameNode) }

// changedKeys is every key whose value differs between a and b.
func changedKeys(a, b yamlFields) []string {
	var keys []string
	for key, n := range a {
		if !sameNode(n, b[key]) {
			keys = append(keys, key)
		}
	}
	for key := range b {
		if a[key] == nil {
			keys = append(keys, key)
		}
	}
	return keys
}

// heldKey is the class of a change to a workflow's or a job's key that leaves it
// as n, for a key no rule calls ordinary.
func heldKey(key string, n *yaml.Node) WorkflowClass {
	class := WorkflowSetting
	switch key {
	case "permissions":
		class = permissionClass(n)
	case "secrets":
		class = WorkflowSecrets
	case "environment":
		class = WorkflowEnvironment
	case "on":
		class = WorkflowTrigger
	case "uses":
		class = WorkflowReusable
	}
	return orSecrets(class, n)
}

// orSecrets is class, or WorkflowSecrets when n names a secret and class does
// not come before it.
func orSecrets(class WorkflowClass, n *yaml.Node) WorkflowClass {
	if namesSecret(n) {
		return firstClass(class, WorkflowSecrets)
	}
	return class
}

// diffWorkflow is the class of every difference between old and edited, none
// when no value differs.
func diffWorkflow(old, edited workflow, required []string) []WorkflowClass {
	var classes []WorkflowClass
	for _, key := range changedKeys(old.top, edited.top) {
		if key != "jobs" {
			classes = append(classes, heldKey(key, edited.top[key]))
		}
	}
	var known []yamlFields
	for _, job := range old.jobs {
		known = append(known, job.steps...)
	}
	held, needed := old.requiredJobs(required)
	heldNow, _ := edited.requiredJobs(required)
	for id, job := range old.jobs {
		now, kept := edited.jobs[id]
		switch {
		case kept:
			changes := diffJob(job, now, held[id], known)
			if needed[id] && len(changes) > 0 {
				// A new last step or a short time limit could fail it.
				changes = append(changes, WorkflowRequiredCheck)
			}
			classes = append(classes, changes...)
		case held[id]:
			classes = append(classes, WorkflowRequiredCheck)
		default:
			classes = append(classes, WorkflowRemoved)
		}
	}
	for id, job := range edited.jobs {
		if _, had := old.jobs[id]; !had {
			classes = append(classes, newJob(job, heldNow[id], known)...)
		}
	}
	return classes
}

// requiredJobs is held, the jobs whose check may be one of required and every job
// one of those needs, and needed, the second kind alone. A job is skipped when one
// it needs fails, and a skipped check counts as passed.
func (w workflow) requiredJobs(required []string) (held, needed map[string]bool) {
	held, needed = map[string]bool{}, map[string]bool{}
	var hold func(id string)
	hold = func(id string) {
		if held[id] {
			return
		}
		held[id] = true
		needs := w.jobs[id].fields["needs"]
		if needs == nil {
			return
		}
		for other := range w.jobs {
			// GitHub matches job ids without their case.
			names := func(n *yaml.Node) bool { return strings.EqualFold(n.Value, other) }
			if names(needs) || slices.ContainsFunc(needs.Content, names) {
				needed[other] = true
				hold(other)
			}
		}
	}
	for id, job := range w.jobs {
		if mayBeRequired(id, job, required) {
			hold(id)
		}
	}
	return held, needed
}

// mayBeRequired reports whether job id can report one of the required checks:
// under its id or its name, alone or followed by the matrix values or the called
// job GitHub adds. An unknown list, or a name an expression makes, may be any.
func mayBeRequired(id string, job workflowJob, required []string) bool {
	names := []string{id}
	if n := job.fields["name"]; n != nil {
		names = append(names, n.Value)
	}
	if len(required) == 0 || slices.ContainsFunc(names, hasExpression) {
		return true
	}
	return slices.ContainsFunc(required, func(check string) bool {
		check = strings.ToLower(check)
		return slices.ContainsFunc(names, func(name string) bool {
			name = strings.ToLower(name)
			return check == name || strings.HasPrefix(check, name+" (") || strings.HasPrefix(check, name+" / ")
		})
	})
}

// diffJob is the class of every difference between two versions of a job. known
// is the steps the file had.
func diffJob(old, edited workflowJob, required bool, known []yamlFields) []WorkflowClass {
	var classes []WorkflowClass
	for _, key := range changedKeys(old.fields, edited.fields) {
		n := edited.fields[key]
		switch key {
		case "steps":
			classes = append(classes, diffSteps(old.steps, edited.steps, required, known)...)
		case "timeout-minutes":
			classes = append(classes, minutesClass(n))
		default:
			classes = append(classes, heldKey(key, n))
		}
	}
	return classes
}

func newJob(job workflowJob, required bool, known []yamlFields) []WorkflowClass {
	classes := []WorkflowClass{WorkflowOrdinary}
	if required {
		classes = append(classes, WorkflowRequiredCheck)
	}
	for key, n := range job.fields {
		switch {
		case key == "name", key == "runs-on", key == "permissions" && plainPermissions(n):
			// Another runner makes the file not plain, and an expression in the name
			// makes the job one that may be required.
		case key == "steps":
			for _, step := range job.steps {
				classes = append(classes, newStep(step, known))
			}
		case key == "timeout-minutes":
			classes = append(classes, minutesClass(n))
		default:
			classes = append(classes, heldKey(key, n))
		}
	}
	return classes
}

// diffSteps is the class of every difference between a job's steps. In a
// required job only steps after the last may be added: an earlier one could
// change what the later ones run.
func diffSteps(old, edited []yamlFields, required bool, known []yamlFields) []WorkflowClass {
	if required && (len(edited) < len(old) || !slices.EqualFunc(old, edited[:len(old)], sameFields)) {
		return []WorkflowClass{WorkflowRequiredCheck}
	}
	for len(old) > 0 && len(edited) > 0 && sameFields(old[len(old)-1], edited[len(edited)-1]) {
		old, edited = old[:len(old)-1], edited[:len(edited)-1]
	}
	if len(edited) < len(old) {
		return []WorkflowClass{WorkflowRemoved}
	}
	var classes []WorkflowClass
	for i, step := range edited {
		if i < len(old) {
			classes = append(classes, editedStep(old[i], step)...)
		} else {
			classes = append(classes, newStep(step, known))
		}
	}
	return classes
}

// newStep is the class of adding step. One that uses an action must repeat a
// step the file already had, its name aside.
func newStep(step yamlFields, known []yamlFields) WorkflowClass {
	if uses := step["uses"]; uses != nil {
		if slices.ContainsFunc(known, func(have yamlFields) bool { return sameFields(unnamed(have), unnamed(step)) }) {
			return literalOrAbsent(step["name"])
		}
		class := newActionClass(uses.Value)
		for _, n := range step {
			class = orSecrets(class, n)
		}
		return class
	}
	var classes []WorkflowClass
	for key, n := range step {
		classes = append(classes, runStepClass(key, n))
	}
	return firstClass(classes...)
}

func unnamed(step yamlFields) yamlFields {
	out := maps.Clone(step)
	delete(out, "name")
	return out
}

// editedStep is the class of every difference between two versions of a step.
func editedStep(old, edited yamlFields) []WorkflowClass {
	var classes []WorkflowClass
	for _, key := range changedKeys(old, edited) {
		n := edited[key]
		class := runStepClass(key, n)
		switch {
		case key == "uses" && old["uses"] != nil && n != nil:
			class = versionClass(old["uses"].Value, n.Value)
		case key == "env" && edited["uses"] != nil:
			// An action reads its inputs from its environment too.
			class = orSecrets(WorkflowAction, n)
		}
		classes = append(classes, class)
	}
	return classes
}

// runStepClass is the class of a change that leaves key of a run step as n.
// Changes to an action's own version and environment are editedStep's.
func runStepClass(key string, n *yaml.Node) WorkflowClass {
	switch key {
	case "run":
		return literalClass(n)
	case "name", "working-directory":
		return literalOrAbsent(n)
	case "env":
		if n == nil || n.Kind != yaml.MappingNode {
			return literalOrAbsent(n)
		}
		class := WorkflowOrdinary
		for _, c := range n.Content {
			class = firstClass(class, literalClass(c))
		}
		return class
	case "timeout-minutes":
		return minutesClass(n)
	case "uses":
		if n != nil {
			return newActionClass(n.Value)
		}
		return WorkflowAction
	case "with":
		return orSecrets(WorkflowAction, n)
	default:
		return heldKey(key, n)
	}
}

func literalOrAbsent(n *yaml.Node) WorkflowClass {
	if n == nil {
		return WorkflowOrdinary
	}
	return literalClass(n)
}

// literalClass is ordinary for one scalar with no expression in it.
func literalClass(n *yaml.Node) WorkflowClass {
	switch {
	case n == nil || n.Kind != yaml.ScalarNode || n.Tag == "!!null":
		return WorkflowSetting
	case namesSecret(n):
		return WorkflowSecrets
	case hasExpression(n.Value):
		return WorkflowExpression
	}
	return WorkflowOrdinary
}

var minutes = regexp.MustCompile(`^[1-9][0-9]{0,3}$`)

func minutesClass(n *yaml.Node) WorkflowClass {
	if n != nil && n.Tag == "!!int" && minutes.MatchString(n.Value) {
		return WorkflowOrdinary
	}
	return WorkflowSetting
}

// The actions whose arrival is named for what it brings. Any other new action
// waits too, as WorkflowAction.
var (
	signInActions    = []string{"google-github-actions/auth", "aws-actions/configure-aws-credentials", "azure/login"}
	publisherActions = []string{
		"docker/login-action", "docker/build-push-action", "softprops/action-gh-release", "pypa/gh-action-pypi-publish",
		"actions/deploy-pages",
	}
)

func newActionClass(uses string) WorkflowClass {
	action, _, _ := strings.Cut(strings.ToLower(uses), "@")
	switch {
	case slices.Contains(signInActions, action):
		return WorkflowCloudSignIn
	case slices.Contains(publisherActions, action):
		return WorkflowPublisher
	}
	return WorkflowAction
}

// releaseRef is an action in a repository at a version such as v4 or 4.1.2. The
// major is at most three digits, so no abbreviated commit is one.
var releaseRef = regexp.MustCompile(`^[\w-]+/[\w./-]+@v?([0-9]{1,3})(?:\.([0-9]{1,4}))?(?:\.([0-9]{1,4}))?$`)

// versionClass is ordinary for the same action moved to a release no older. A
// name such as v4 resolves only in the action's own repository, while a commit
// can come from any fork of it, so a move to or from a commit waits.
func versionClass(old, edited string) WorkflowClass {
	from, to := releaseRef.FindStringSubmatch(old), releaseRef.FindStringSubmatch(edited)
	was, _, _ := strings.Cut(old, "@")
	if now, _, _ := strings.Cut(edited, "@"); !strings.EqualFold(was, now) {
		return newActionClass(edited)
	}
	if from == nil || to == nil {
		return WorkflowAction
	}
	for i := 1; i < len(to) && to[i] != ""; i++ {
		a, _ := strconv.Atoi(from[i])
		b, _ := strconv.Atoi(to[i])
		if a != b {
			if b < a {
				return WorkflowAction
			}
			break
		}
	}
	return WorkflowOrdinary
}
