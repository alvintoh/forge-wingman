package runner

import (
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v4"
)

// mainRef is the ref every guard, filter and key here is limited to.
const mainRef = "refs/heads/main"

// maxJobMinutes is GitHub's limit on a job on one of its runners, which is also
// the limit a job has when it names none.
const maxJobMinutes = 360

// Actions that hand a job an identity, and actions that publish. A new one, or a
// new input to one, waits whatever its version.
var (
	appTokenAction  = "actions/create-github-app-token"
	identityActions = []string{
		appTokenAction, "google-github-actions/auth", "aws-actions/configure-aws-credentials", "azure/login",
	}
	publisherActions = []string{
		"docker/login-action", "docker/build-push-action", "softprops/action-gh-release", "pypa/gh-action-pypi-publish",
		"actions/deploy-pages",
	}
)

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

// scalars is every key and value under n.
func scalars(n *yaml.Node) []string {
	if n == nil {
		return nil
	}
	if n.Kind == yaml.ScalarNode {
		return []string{n.Value}
	}
	var out []string
	for _, c := range n.Content {
		out = append(out, scalars(c)...)
	}
	return out
}

// mapping is n's values by key, none when n is not a mapping.
func mapping(n *yaml.Node) yamlFields {
	fields, _ := fieldsOf(n, nil)
	return fields
}

func value(n *yaml.Node) string {
	if n == nil {
		return ""
	}
	return n.Value
}

// ---- What a job may do ----

// tokenLevel orders what a permission allows. A level it does not know is the most.
func tokenLevel(s string) int {
	switch s {
	case "none":
		return 0
	case "read":
		return 1
	case "write":
		return 2
	}
	return 3
}

// jobPermissions is the levels job's token has by scope, "*" standing for every
// scope it does not name. A job with no permissions of its own has the workflow's.
// With neither it has the repository's default, which may be write.
func (w workflow) jobPermissions(job workflowJob) map[string]int {
	n := job.fields["permissions"]
	if n == nil {
		n = w.top["permissions"]
	}
	switch {
	case n != nil && n.Value == "read-all":
		return map[string]int{"*": tokenLevel("read")}
	case n == nil || n.Kind != yaml.MappingNode:
		return map[string]int{"*": tokenLevel("write"), "id-token": tokenLevel("write")}
	}
	levels := map[string]int{"*": tokenLevel("none")}
	for scope, level := range mapping(n) {
		levels[scope] = tokenLevel(level.Value)
	}
	return levels
}

func levelOf(levels map[string]int, scope string) int {
	if level, ok := levels[scope]; ok {
		return level
	}
	return levels["*"]
}

// canWrite reports whether levels allow any write but signing in to a cloud.
func canWrite(levels map[string]int) bool {
	for scope, level := range levels {
		if scope != "id-token" && level > tokenLevel("read") {
			return true
		}
	}
	return false
}

func signsIn(levels map[string]int) bool { return levelOf(levels, "id-token") > tokenLevel("read") }

// heldWrites are the permissions a token may be given to read but not to write:
// writing actions starts and cancels workflows, and writing checks or statuses can
// report a required check as passed.
var heldWrites = []string{"actions", "checks", "statuses"}

// grantableScopes are the permissions a token may be given without the owner, to
// read and, outside heldWrites, to write.
var grantableScopes = []string{
	"actions", "artifact-metadata", "attestations", "checks", "contents", "deployments", "discussions", "issues",
	"models", "packages", "pages", "pull-requests", "repository-projects", "security-events", "statuses",
}

// widened is the classes of what edited allows and old does not, of the scopes
// that wait.
func widened(old, edited map[string]int) []WorkflowClass {
	var classes []WorkflowClass
	for _, scopes := range []map[string]int{old, edited} {
		for scope := range scopes {
			level := levelOf(edited, scope)
			reads := level == tokenLevel("read")
			switch {
			case level <= levelOf(old, scope):
			case scope == "id-token" && !reads:
				classes = append(classes, WorkflowCloudSignIn)
			case level > tokenLevel("write"), !reads && (scope == "*" || slices.Contains(heldWrites, scope)),
				scope != "*" && scope != "id-token" && !slices.Contains(grantableScopes, scope):
				classes = append(classes, WorkflowPermissions)
			}
		}
	}
	return classes
}

// raised reports whether edited allows anything old does not.
func raised(old, edited map[string]int) bool {
	for _, scopes := range []map[string]int{old, edited} {
		for scope := range scopes {
			if levelOf(edited, scope) > levelOf(old, scope) {
				return true
			}
		}
	}
	return false
}

// hasPower reports whether job can do more than read the repository: write with
// its token, sign in to a cloud, run in an environment, or read a secret.
func (w workflow) hasPower(job workflowJob) bool {
	levels := w.jobPermissions(job)
	return canWrite(levels) || signsIn(levels) || job.fields["environment"] != nil || w.namesSecret(job)
}

// namesSecret reports whether job is given a secret other than its own token.
func (w workflow) namesSecret(job workflowJob) bool {
	return len(w.secretsOf(job)) > 0 || job.fields["secrets"] != nil
}

// secretsOf is every key job is given, its own token aside.
func (w workflow) secretsOf(job workflowJob) map[string]bool {
	keys := keysIn(mintedBy(job), append(slices.Collect(maps.Values(job.fields)), w.top["env"])...)
	delete(keys, tokenKey)
	return keys
}

// sharedSecret reports whether every step of job is given a secret, through the
// job's env or the workflow's.
func (w workflow) sharedSecret(job workflowJob) bool {
	keys := keysIn(nil, job.fields["env"], w.top["env"])
	delete(keys, tokenKey)
	return len(keys) > 0
}

// ---- What a branch can run before anyone reads it ----

// mainOnlyTriggers start the default branch's copy of a workflow, never a
// branch's own.
var mainOnlyTriggers = []string{
	"schedule", "pull_request_target", "workflow_run", "issues", "issue_comment", "repository_dispatch",
}

// insiderEvents are the events only someone who can write to the repository, or
// its own schedule, causes. A calling workflow answers for what starts it.
var insiderEvents = []string{
	"push", "schedule", "workflow_dispatch", "repository_dispatch", "workflow_call", "merge_group", "release", "create", "delete",
}

// outsiderStarts reports whether someone outside can start w with its keys. A pull
// request from outside runs with none.
func (w workflow) outsiderStarts() bool {
	for event := range w.triggers() {
		if event != "pull_request" && !slices.Contains(insiderEvents, event) {
			return true
		}
	}
	return false
}

// checkoutPair is the repository and the ref a step checks out, both empty for the
// workflow's own.
type checkoutPair struct{ repository, ref string }

func checkoutsOf(job workflowJob) []checkoutPair {
	var pairs []checkoutPair
	for _, step := range job.steps {
		with := mapping(step["with"])
		if pair := (checkoutPair{value(with["repository"]), value(with["ref"])}); actionOf(step) == "actions/checkout" && pair != (checkoutPair{}) {
			pairs = append(pairs, pair)
		}
	}
	return pairs
}

// outsiders reports whether someone outside may choose what c checks out: a pull
// request's ref, or any value GitHub does not fix.
func (c checkoutPair) outsiders() bool {
	return strings.Contains(c.ref, "pull/") ||
		slices.ContainsFunc(contexts(c.repository+" "+c.ref), func(ref string) bool { return !fixedRefs.MatchString(ref) })
}

var (
	fetchesPull = regexp.MustCompile(`(?i)\bgh\s+pr\s+checkout\b|\bpull/`)
	fetchesCode = regexp.MustCompile(`(?i)\bgit\b.*\b(fetch|checkout|clone|pull|switch|worktree|merge|reset)\b|\bgh\s+(repo\s+clone|run\s+download)\b`)
	outsideHead = regexp.MustCompile(`^github\.(head_ref|event\.pull_request\.head\..*|event\.workflow_run\.(head_.*|id))$`)
)

// runsOutsiderCode reports whether job fetches code an outsider wrote, as far as
// its steps show: a checkout, a script that fetches a pull request, or a pull
// request's head handed to a script that fetches or to another workflow.
func (w workflow) runsOutsiderCode(job workflowJob) bool {
	if slices.ContainsFunc(checkoutsOf(job), checkoutPair.outsiders) {
		return true
	}
	fetches := job.fields["uses"] != nil
	for _, step := range job.steps {
		run := value(step["run"])
		if fetchesPull.MatchString(run) {
			return true
		}
		fetches = fetches || fetchesCode.MatchString(run) || actionOf(step) == "actions/download-artifact" && mapping(step["with"])["run-id"] != nil
	}
	nodes := append(slices.Collect(maps.Values(job.fields)), w.top["env"])
	return fetches && slices.ContainsFunc(nodes, func(n *yaml.Node) bool {
		return slices.ContainsFunc(scalars(n), func(s string) bool { return slices.ContainsFunc(contexts(s), outsideHead.MatchString) })
	})
}

// risksKeys reports whether a job of w has power while an outsider can start w or
// one of its jobs runs an outsider's code. A job can hand code or text to another
// in more ways than the steps show, so the file is judged as a whole.
func (w workflow) risksKeys() bool {
	jobs := slices.Collect(maps.Values(w.jobs))
	return slices.ContainsFunc(jobs, w.hasPower) && (w.outsiderStarts() || slices.ContainsFunc(jobs, w.runsOutsiderCode))
}

// triggers is w's events, each with its settings, a null node and never nil for one
// that has none.
func (w workflow) triggers() yamlFields {
	on := w.top["on"]
	if on == nil {
		return nil
	}
	if on.Kind == yaml.MappingNode {
		return mapping(on)
	}
	events := yamlFields{}
	for _, name := range scalars(on) {
		events[name] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null"}
	}
	return events
}

// branchCanRun reports whether a branch or a pull request can start its own copy
// of w. A workflow another calls runs wherever its caller does.
func (w workflow) branchCanRun() bool {
	for event, n := range w.triggers() {
		if slices.Contains(mainOnlyTriggers, event) {
			continue
		}
		filters := mapping(n)
		if event == "push" && filters["tags"] == nil && filters["tags-ignore"] == nil && slices.Equal(scalars(filters["branches"]), []string{"main"}) {
			continue
		}
		return true
	}
	return false
}

// givesABranchPower reports whether a run of w from an unread branch gets a token
// that can write, a machine GitHub does not host, or, unless they are refused off
// main, an environment, a secret or a cloud identity.
func (w workflow) givesABranchPower(keysOnMainOnly bool) bool {
	if !w.branchCanRun() {
		return false
	}
	for _, job := range w.jobs {
		if slices.Contains(conditions(job.fields["if"]), "github.ref == '"+mainRef+"'") || job.fields["environment"] != nil && keysOnMainOnly {
			continue
		}
		levels := w.jobPermissions(job)
		if canWrite(levels) || job.fields["uses"] == nil && !hostedRunner(job.fields["runs-on"]) || !keysOnMainOnly && w.hasPower(job) {
			return true
		}
	}
	return false
}

var hostedRunnerLabel = regexp.MustCompile(`^ubuntu-(latest|slim|[0-9]{2}\.04(-arm)?)$`)

func hostedRunner(n *yaml.Node) bool { return hostedRunnerLabel.MatchString(value(n)) }

// ---- Expressions ----

// tokenKey stands for the job's own token among the keys keysIn finds.
const tokenKey = "github.token"

var (
	secretIndex = regexp.MustCompile(`^(?i:secrets)\s*\[\s*'([A-Za-z_]\w*)'\s*\]$`)
	// quoted is a string, or a secret named by one.
	quoted     = regexp.MustCompile(`\b(?i:secrets)\s*\[\s*'[A-Za-z_]\w*'\s*\]|'(?:[^']|'')*'`)
	ofCall     = regexp.MustCompile(`\)(?:\s*\.\s*[\w*-]+)+`)
	contextRef = regexp.MustCompile(`\b[A-Za-z_][\w-]*(?:\s*\.\s*[\w*-]+)*(?:\s*[\[(])?`)
	// fixedRefs are contexts GitHub fills with a number, a hash or a name no
	// outsider picks, so they are safe inside a script.
	fixedRefs = regexp.MustCompile(`^(github\.(sha|run_id|run_number|run_attempt|repository|repository_id|repository_owner|event_name|workspace|job|server_url|api_url|event\.pull_request\.number|event\.number)|runner\.\w+|job\.status)$`)
	// outsiderRefs are contexts that hold text anyone who opens a pull request or an
	// issue can write.
	outsiderRefs = regexp.MustCompile(`^github\.(head_ref|ref|ref_name|actor|triggering_actor|event)(\..*)?$`)
)

// contexts is every context s names in an expression, in lower case. One it
// cannot follow, such as an index or a whole context, ends in "[".
func contexts(s string) []string {
	var refs []string
	for {
		_, after, found := strings.Cut(s, "${{")
		if !found {
			return refs
		}
		end := expressionEnd(after)
		if end < 0 {
			return append(refs, "[")
		}
		refs, s = append(refs, contextsOf(after[:end])...), after[end+2:]
	}
}

// expressionEnd is where the }} that closes an expression is in s, the first one
// outside a string, and -1 with none.
func expressionEnd(s string) int {
	inString := false
	for i := range len(s) {
		if s[i] == '\'' {
			inString = !inString
		}
		if !inString && strings.HasPrefix(s[i:], "}}") {
			return i
		}
	}
	return -1
}

// contextsOf is every context the expression e names. secrets['X'] is secrets.x.
func contextsOf(e string) []string {
	var refs []string
	e = quoted.ReplaceAllStringFunc(e, func(s string) string {
		if m := secretIndex.FindStringSubmatch(s); m != nil {
			return "secrets." + m[1]
		}
		return "''"
	})
	e = ofCall.ReplaceAllString(e, ")")
	for _, ref := range contextRef.FindAllString(e, -1) {
		ref = strings.ToLower(strings.Join(strings.Fields(ref), ""))
		switch {
		case strings.HasSuffix(ref, "(") || slices.Contains([]string{"true", "false", "null", "nan", "infinity"}, ref):
		case strings.HasSuffix(ref, "[") || strings.Contains(ref, "*") || !strings.Contains(ref, "."):
			refs = append(refs, strings.TrimSuffix(ref, "[")+"[")
		default:
			refs = append(refs, ref)
		}
	}
	return refs
}

// keysIn is every secret and token the expressions under nodes name. The outputs
// of the steps in minted, which make a token, count as one.
func keysIn(minted map[string]bool, nodes ...*yaml.Node) map[string]bool {
	keys := map[string]bool{}
	for _, n := range nodes {
		for _, s := range scalars(n) {
			for _, ref := range contexts(s) {
				step := strings.Split(ref, ".")
				switch {
				case ref == "secrets.github_token", ref == tokenKey, ref == "github[":
					keys[tokenKey] = true
				case step[0] == "secrets", step[0] == "secrets[", ref == "[":
					keys[ref] = true
				case step[0] == "steps" && len(step) > 1 && minted[step[1]], ref == "steps[" && len(minted) > 0:
					keys[ref] = true
				}
			}
		}
	}
	return keys
}

// newKeys is WorkflowSecrets when have lacks a key in now that is not in known,
// and nothing when it does not. The job's own token counts only where it can write.
func newKeys(have, known, now map[string]bool, tokenWrites bool) []WorkflowClass {
	for key := range now {
		if !have[key] && !known[key] && (key != tokenKey || tokenWrites) {
			return []WorkflowClass{WorkflowSecrets}
		}
	}
	return nil
}

// anyKey reports whether a value under n that is not the same under was may hold
// any key: an index the classifier cannot follow, or all of them.
func anyKey(minted map[string]bool, was, n *yaml.Node) bool {
	if n == nil || was != nil && sameNode(was, n) {
		return false
	}
	if n.Kind == yaml.MappingNode {
		before := mapping(was)
		for key, v := range mapping(n) {
			if anyKey(minted, before[key], v) {
				return true
			}
		}
		return false
	}
	for key := range keysIn(minted, n) {
		if strings.ContainsAny(key, "[*") {
			return true
		}
	}
	return false
}

// knownKeys is the keys another part of the file may be given: each secret the file
// names one by one, the job's token, and the tokens the steps in minted make.
func (d workflowDiff) knownKeys(minted map[string]bool) map[string]bool {
	known := keysIn(minted, d.old.root)
	known[tokenKey] = true
	maps.DeleteFunc(known, func(key string, _ bool) bool { return strings.ContainsAny(key, "[*") })
	return known
}

// usesOthers reports whether job runs code from another repository.
func usesOthers(job workflowJob) bool {
	return otherUse(job.fields) || slices.ContainsFunc(job.steps, otherUse)
}

func otherUse(fields yamlFields) bool {
	return fields["uses"] != nil && !localUse(value(fields["uses"]))
}

// dataClass is the class of a changed value a job reads as data. was is the value
// it replaces: a context the classifier cannot follow may stay but not arrive.
func dataClass(was, n *yaml.Node) WorkflowClass {
	have := map[string]bool{}
	for _, s := range scalars(was) {
		for _, ref := range contexts(s) {
			have[ref] = true
		}
	}
	for _, s := range scalars(n) {
		for _, ref := range contexts(s) {
			if strings.HasSuffix(ref, "[") && !have[ref] {
				return WorkflowExpression
			}
		}
	}
	return WorkflowOrdinary
}

// scriptClass is the class of a changed value that is run as code. used is the
// contexts the job's scripts already held.
func scriptClass(n *yaml.Node, used map[string]bool) WorkflowClass {
	if n != nil && (n.Kind != yaml.ScalarNode || n.Tag == "!!null") {
		return WorkflowSetting
	}
	for _, ref := range contexts(value(n)) {
		if !fixedRefs.MatchString(ref) && (!used[ref] || outsiderRefs.MatchString(ref)) {
			return WorkflowExpression
		}
	}
	return WorkflowOrdinary
}

// loaderEnv are the variables that make a program run what they name.
var loaderEnv = regexp.MustCompile(`(?i)^(PATH|BASH_ENV|ENV|LD_.*|NODE_OPTIONS|PYTHON.*|GIT_.*|GOFLAGS|INPUT_.*)$`)

// envClass is the class of a changed env. It must name each variable, none may
// take text an outsider can write, and no expression may fill one that is run or
// that an action reads as an input.
func envClass(was, n *yaml.Node) WorkflowClass {
	if n != nil && n.Kind != yaml.MappingNode && n.Tag != "!!null" {
		return WorkflowExpression
	}
	for name, v := range mapping(n) {
		if !sameNode(mapping(was)[name], v) &&
			(slices.ContainsFunc(contexts(value(v)), isOutsider) || loaderEnv.MatchString(name) && hasExpression(value(v))) {
			return WorkflowExpression
		}
	}
	return dataClass(was, n)
}

// feedsScript reports whether a changed value under n holds text an outsider can
// write and a script in w reads it by name, as an output NAME.
func (w workflow) feedsScript(was, n *yaml.Node) bool {
	for name, v := range mapping(n) {
		if sameNode(mapping(was)[name], v) || !slices.ContainsFunc(contexts(value(v)), isOutsider) {
			continue
		}
		for _, job := range w.jobs {
			for _, step := range job.steps {
				if slices.ContainsFunc(contexts(value(step["run"])), func(ref string) bool {
					return strings.HasSuffix(ref, "."+strings.ToLower(name)) || strings.HasSuffix(ref, "[")
				}) {
					return true
				}
			}
		}
	}
	return false
}

func isOutsider(ref string) bool {
	return ref == "github[" || outsiderRefs.MatchString(strings.TrimSuffix(ref, "[")) && !fixedRefs.MatchString(ref)
}

func hasExpression(s string) bool { return strings.Contains(s, "${{") }

// conditions is the parts of an if that must all hold. One with an || outside
// brackets, or that does not parse, is a single part. So is one with text around its
// ${{ }}, a space or a line break included: GitHub reads that as a string, which is
// true whatever the expression says.
func conditions(n *yaml.Node) []string {
	s := value(n)
	if inner, ok := strings.CutPrefix(s, "${{"); ok && expressionEnd(inner) == len(inner)-len("}}") {
		s = strings.TrimSuffix(inner, "}}")
	}
	if hasExpression(s) {
		return []string{s}
	}
	if s = strings.TrimSpace(s); s == "" {
		return nil
	}
	var parts []string
	var open []byte
	start, inString := 0, false
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case c == '\'':
			inString = !inString
		case inString:
		case c == '(' || c == '[':
			open = append(open, c)
		case c == ')' || c == ']':
			if len(open) == 0 || (open[len(open)-1] == '(') != (c == ')') {
				return []string{s}
			}
			open = open[:len(open)-1]
		case len(open) == 0 && c == '|':
			return []string{s}
		case len(open) == 0 && c == '&':
			if !strings.HasPrefix(s[i:], "&&") {
				return []string{s}
			}
			parts = append(parts, s[start:i])
			i++
			start = i + 1
		}
	}
	parts = append(parts, s[start:])
	for i := range parts {
		parts[i] = strings.Join(strings.Fields(parts[i]), " ")
	}
	if len(open) > 0 || inString || slices.Contains(parts, "") {
		return []string{s}
	}
	return parts
}

var statusCall = regexp.MustCompile(`(?i)\b(always|failure|cancelled)\s*\(`)

// ---- Jobs a required check depends on ----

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
		for other := range w.jobs {
			// GitHub matches job ids without their case.
			if slices.ContainsFunc(scalars(w.jobs[id].fields["needs"]), func(n string) bool { return strings.EqualFold(n, other) }) {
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

// plainJobName is a name GitHub shows as it is written: printable ASCII, with no
// space at either end and no more than 100 characters.
var plainJobName = regexp.MustCompile(`^[!-~]([ -~]{0,98}[!-~])?$`)

// mayBeRequired reports whether job id can report one of the required checks:
// under its id or its name, alone or with the matrix values, the called job or the
// calling job GitHub adds. An expression in a name stands for any text. An unknown list,
// or a name GitHub may show in another form, may be any.
func mayBeRequired(id string, job workflowJob, required []string) bool {
	names := []string{id}
	if n := job.fields["name"]; n != nil {
		// A name may be written as a called job's, after the calling job's.
		parts := strings.Split(n.Value, " / ")
		names = append(names, n.Value, parts[len(parts)-1])
	}
	if len(required) == 0 || slices.ContainsFunc(names, func(name string) bool { return !plainJobName.MatchString(name) }) {
		return true
	}
	return slices.ContainsFunc(names, func(name string) bool {
		var pattern strings.Builder
		pattern.WriteString(`(?is)^(.* / )?\s*`)
		for i, part := range strings.Split(name, "${{") {
			if i > 0 {
				pattern.WriteString(".*")
				_, part, _ = strings.Cut(part, "}}")
			}
			pattern.WriteString(regexp.QuoteMeta(part))
		}
		pattern.WriteString(`( \(.*| / .*)?$`)
		return slices.ContainsFunc(required, regexp.MustCompile(pattern.String()).MatchString)
	})
}

// ---- The rules ----

// diffWorkflow is the class of every difference between old and edited. old is
// the zero workflow when the file is new.
func diffWorkflow(old, edited workflow, repo repoFacts) []WorkflowClass {
	d := workflowDiff{old: old, edited: edited, actions: map[string]bool{}, checkouts: map[checkoutPair]bool{}}
	for _, uses := range repo.Actions {
		d.actions[uses] = true
	}
	for _, job := range old.jobs {
		d.actions[value(job.fields["uses"])] = true
		for _, step := range job.steps {
			d.actions[value(step["uses"])] = true
		}
		if old.hasPower(job) {
			for _, pair := range checkoutsOf(job) {
				d.checkouts[pair] = true
			}
		}
	}
	// Some difference is known to exist. Each one that is not ordinary adds its class.
	classes := []WorkflowClass{WorkflowOrdinary}
	held, needed := old.requiredJobs(repo.Required)
	heldNow, _ := edited.requiredJobs(repo.Required)
	if edited.risksKeys() && slices.ContainsFunc(changedKeys(old.top, edited.top), func(key string) bool {
		return !slices.Contains([]string{"name", "run-name", "on"}, key)
	}) {
		classes = append(classes, WorkflowOutsiderCode)
	}
	for _, key := range changedKeys(old.top, edited.top) {
		if len(held) > 0 && slices.Contains([]string{"on", "env", "defaults", "concurrency"}, key) {
			classes = append(classes, WorkflowRequiredCheck)
		}
		classes = append(classes, d.topKey(key)...)
	}
	for id, job := range old.jobs {
		now, kept := edited.jobs[id]
		if !kept {
			if held[id] {
				classes = append(classes, WorkflowRequiredCheck)
			}
			if job.fields["if"] != nil && old.hasPower(job) && edited.callable() {
				// A new job may be this one without its if.
				classes = append(classes, WorkflowGuard)
			}
			continue
		}
		if heldNow[id] && !held[id] {
			classes = append(classes, WorkflowRequiredCheck)
		}
		classes = append(classes, widened(old.jobPermissions(job), edited.jobPermissions(now))...)
		changed := changedKeys(job.fields, now.fields)
		if held[id] && slices.ContainsFunc(changed, func(key string) bool { return needed[id] || !d.keepsCheck(key, job, now) }) {
			classes = append(classes, WorkflowRequiredCheck)
		}
		classes = append(classes, d.job(job, now, changed, false)...)
	}
	for id, job := range edited.jobs {
		if _, had := old.jobs[id]; had {
			continue
		}
		if heldNow[id] {
			classes = append(classes, WorkflowRequiredCheck)
		}
		classes = append(classes, widened(d.readable(), edited.jobPermissions(job))...)
		classes = append(classes, d.job(workflowJob{}, job, changedKeys(nil, job.fields), true)...)
	}
	return classes
}

// workflowDiff is one edit, with the actions main's workflows already use and what
// the file's jobs with power already check out.
type workflowDiff struct {
	old, edited workflow
	actions     map[string]bool
	checkouts   map[checkoutPair]bool
}

// readable is what a new job's token may do: read the repository, and read what
// some job of the file already could.
func (d workflowDiff) readable() map[string]int {
	levels := map[string]int{"*": tokenLevel("none"), "contents": tokenLevel("read")}
	for _, job := range d.old.jobs {
		for scope, level := range d.old.jobPermissions(job) {
			levels[scope] = max(levels[scope], min(level, tokenLevel("read")))
		}
	}
	return levels
}

// keepsCheck reports whether a change to key leaves the check a required job
// reports as strong: a time limit fails it, and a script after its last step
// changes no step before it. An action's own first script would run before them.
func (d workflowDiff) keepsCheck(key string, old, edited workflowJob) bool {
	switch key {
	case "timeout-minutes", "permissions":
		return true
	case "steps":
		n := len(old.steps)
		return len(edited.steps) >= n && slices.EqualFunc(old.steps, edited.steps[:n], sameFields) &&
			!slices.ContainsFunc(edited.steps[n:], func(step yamlFields) bool {
				return step["run"] == nil || step["if"] != nil || step["continue-on-error"] != nil
			})
	}
	return false
}

func (d workflowDiff) topKey(key string) []WorkflowClass {
	was, n := d.old.top[key], d.edited.top[key]
	jobs := slices.Collect(maps.Values(d.edited.jobs))
	switch key {
	case "on":
		return d.triggerClasses()
	case "env":
		known := d.knownKeys(nil)
		if slices.ContainsFunc(jobs, usesOthers) {
			known = nil
		}
		classes := append(newKeys(keysIn(nil, was), known, keysIn(nil, n), true), envClass(was, n))
		if anyKey(nil, was, n) {
			classes = append(classes, WorkflowSecrets)
		}
		return classes
	case "defaults":
		return []WorkflowClass{defaultsClass(n)}
	}
	// Permissions are judged by what each job ends up with, and jobs on their own.
	if key == "permissions" || key == "jobs" {
		return nil
	}
	return []WorkflowClass{dataClass(was, n)}
}

func defaultsClass(n *yaml.Node) WorkflowClass {
	if slices.ContainsFunc(scalars(n), hasExpression) {
		return WorkflowExpression
	}
	return WorkflowOrdinary
}

// triggerClasses is WorkflowTrigger when an event an outsider can cause is added or
// fires more often, except a pull request that starts a new file with no keys,
// and WorkflowSecrets when callers are asked for a secret the file never named.
func (d workflowDiff) triggerClasses() []WorkflowClass {
	was, now := d.old.triggers(), d.edited.triggers()
	known := keysIn(nil, d.old.root)
	var classes []WorkflowClass
	for event, n := range now {
		before, had := was[event]
		filters, filtersNow := mapping(before), mapping(n)
		switch {
		case event == "workflow_call":
			// A caller gives a called workflow no more than it holds itself.
			for name := range mapping(filtersNow["secrets"]) {
				if mapping(filters["secrets"])[name] == nil && !known["secrets."+strings.ToLower(name)] {
					classes = append(classes, WorkflowSecrets)
				}
			}
		case slices.Contains(insiderEvents, event), d.old.root == nil && event == "pull_request":
		case !had || !narrower(filters, filtersNow) || !sameNode(before, n) && (isList(before) || isList(n)):
			classes = append(classes, WorkflowTrigger)
		}
	}
	return classes
}

func isList(n *yaml.Node) bool { return n.Kind == yaml.SequenceNode }

// narrower reports whether an event with now's settings fires only when it did
// with was's.
func narrower(was, now yamlFields) bool {
	for _, key := range changedKeys(was, now) {
		old, edited := scalars(was[key]), scalars(now[key])
		if !slices.Contains([]string{"branches", "tags", "paths", "types"}, key) || len(edited) == 0 || was[key] == nil && key != "paths" ||
			slices.ContainsFunc(append(old, edited...), func(s string) bool { return strings.HasPrefix(s, "!") }) ||
			was[key] != nil && slices.ContainsFunc(edited, func(s string) bool { return !slices.Contains(old, s) }) {
			return false
		}
	}
	return true
}

// callable reports whether another workflow can start w, for whoever started that.
func (w workflow) callable() bool { return w.triggers()["workflow_call"] != nil }

// losesGuard reports whether the if of a job or step with power, in a workflow
// another can call, no longer says what it did, or now runs after a failure.
func (d workflowDiff) losesGuard(was, n *yaml.Node) bool {
	return d.edited.callable() && (was != nil || statusCall.MatchString(value(n)))
}

// unpinnedClass is WorkflowAction when job gains power and holds code from another
// repository that is not one main uses, named by its commit.
func (d workflowDiff) unpinnedClass(old, edited workflowJob) WorkflowClass {
	have := d.old.secretsOf(old)
	gains := d.edited.hasPower(edited) && !d.old.hasPower(old) || raised(d.old.jobPermissions(old), d.edited.jobPermissions(edited)) ||
		slices.ContainsFunc(slices.Collect(maps.Keys(d.edited.secretsOf(edited))), func(key string) bool { return !have[key] })
	unknown := func(fields yamlFields) bool {
		uses := value(fields["uses"])
		return otherUse(fields) && (!pinned.MatchString(uses) || !d.actions[uses])
	}
	if gains && (edited.fields["container"] != nil || edited.fields["services"] != nil || unknown(edited.fields) || slices.ContainsFunc(edited.steps, unknown)) {
		return WorkflowAction
	}
	return WorkflowOrdinary
}

// job is the class of every changed key of a job.
func (d workflowDiff) job(old, edited workflowJob, changed []string, added bool) []WorkflowClass {
	power := d.edited.hasPower(edited)
	minted := mintedBy(edited)
	tokenWrites := canWrite(d.edited.jobPermissions(edited))
	var classes []WorkflowClass
	if !added {
		classes = append(classes, d.unpinnedClass(old, edited))
	}
	for _, pair := range checkoutsOf(edited) {
		if power && !d.checkouts[pair] {
			// It could check out code nobody here wrote.
			classes = append(classes, WorkflowAction)
		}
	}
	for _, key := range changed {
		was, n := old.fields[key], edited.fields[key]
		class := WorkflowOrdinary
		switch key {
		case "steps":
			classes = append(classes, d.steps(old, edited, power)...)
			continue
		case "permissions":
			continue
		case "runs-on":
			if !hostedRunner(n) {
				class = WorkflowSetting
			}
		case "environment":
			class = WorkflowEnvironment
		case "uses":
			if !added || !localUse(value(n)) {
				class = WorkflowReusable
			}
		case "container", "services":
			if n != nil {
				class = WorkflowAction
			}
		case "timeout-minutes":
			class = minutesClass(n)
		case "defaults":
			class = defaultsClass(n)
		case "env":
			class = envClass(was, n)
		case "outputs":
			class = dataClass(was, n)
			if d.edited.feedsScript(was, n) {
				class = WorkflowExpression
			}
		case "with":
			class = dataClass(was, n)
			for name, v := range mapping(n) {
				// The called workflow may read an input in a script.
				if !sameNode(mapping(was)[name], v) && slices.ContainsFunc(contexts(value(v)), isOutsider) {
					class = WorkflowExpression
				}
			}
		case "if":
			if power && !added && d.losesGuard(was, n) {
				class = WorkflowGuard
			}
		case "needs":
			if power && d.edited.callable() && slices.ContainsFunc(scalars(was), func(id string) bool { return !slices.Contains(scalars(n), id) }) {
				class = WorkflowGuard
			}
		case "strategy":
			class = dataClass(was, n)
			if power && was != nil {
				class = WorkflowGuard
			}
		case "continue-on-error":
			if n != nil {
				class = WorkflowGuard
			}
		default:
			class = dataClass(was, n)
		}
		have := keysIn(mintedBy(old), was, d.old.top["env"])
		now := keysIn(minted, n)
		if key == "secrets" && value(n) == "inherit" && value(was) != "inherit" {
			now["secrets["] = true
		}
		var known map[string]bool
		if (key == "env" || key == "secrets") && !usesOthers(edited) {
			known = d.knownKeys(nil)
		}
		if anyKey(minted, was, n) {
			classes = append(classes, WorkflowSecrets)
		}
		classes = append(append(classes, class), newKeys(have, known, now, tokenWrites)...)
	}
	return classes
}

// localUse reports whether uses names something in this repository, at the
// commit the workflow is.
func localUse(uses string) bool {
	return strings.HasPrefix(uses, "./") || strings.HasPrefix(uses, "$/")
}

// actionOf is the action a step uses, without its version, in lower case.
func actionOf(step yamlFields) string {
	action, _, _ := strings.Cut(value(step["uses"]), "@")
	return strings.ToLower(action)
}

// mintedBy is the ids of job's steps that make a token.
func mintedBy(job workflowJob) map[string]bool {
	ids := map[string]bool{}
	for _, step := range job.steps {
		if id := step["id"]; id != nil && slices.Contains(identityActions, actionOf(step)) {
			ids[strings.ToLower(id.Value)] = true
		}
	}
	return ids
}

// steps is the class of every changed or new step.
func (d workflowDiff) steps(old, edited workflowJob, power bool) []WorkflowClass {
	used := map[string]bool{}
	for _, step := range old.steps {
		for _, ref := range contexts(value(step["run"])) {
			used[ref] = true
		}
	}
	shared := []*yaml.Node{old.fields["env"], d.old.top["env"]}
	tokenWrites := canWrite(d.edited.jobPermissions(edited))
	var classes []WorkflowClass
	pairs := pairSteps(old.steps, edited.steps)
	for i, step := range edited.steps {
		was := pairs[i]
		if was != nil && sameFields(was, step) {
			continue
		}
		have := keysIn(mintedBy(old), append(slices.Collect(maps.Values(was)), shared...)...)
		now := keysIn(mintedBy(edited), slices.Collect(maps.Values(step))...)
		var known map[string]bool
		if !otherUse(step) {
			known = d.knownKeys(mintedBy(old))
		}
		classes = append(classes, newKeys(have, known, now, tokenWrites)...)
		if was == nil && otherUse(step) && d.edited.sharedSecret(edited) {
			classes = append(classes, WorkflowSecrets)
		}
		for _, key := range changedKeys(was, step) {
			before, n := was[key], step[key]
			if anyKey(mintedBy(edited), before, n) {
				classes = append(classes, WorkflowSecrets)
			}
			switch key {
			case "run", "shell":
				classes = append(classes, scriptClass(n, used))
			case "env":
				classes = append(classes, envClass(before, n))
			case "timeout-minutes":
				classes = append(classes, minutesClass(n))
			case "uses":
				classes = append(classes, d.useClass(was, step, power))
			case "with":
				classes = append(classes, d.withClass(was, step, power, tokenWrites, used))
			case "if":
				if was != nil && power && d.losesGuard(before, n) {
					classes = append(classes, WorkflowGuard)
				}
			default:
				classes = append(classes, dataClass(before, n))
			}
		}
	}
	return classes
}

// pairSteps is the old step each edited step is a version of, nil for a new one.
// Only a step that still uses the same action, or still runs a script, is one.
func pairSteps(old, edited []yamlFields) []yamlFields {
	pairs, taken := make([]yamlFields, len(edited)), make([]bool, len(old))
	same := func(key string) func(a, b yamlFields) bool {
		return func(a, b yamlFields) bool { return a[key] != nil && sameNode(a[key], b[key]) }
	}
	for _, match := range []func(a, b yamlFields) bool{
		sameFields, same("id"), same("name"), same("run"), func(_, _ yamlFields) bool { return true },
	} {
		for i, step := range edited {
			for j, was := range old {
				if pairs[i] == nil && !taken[j] && actionOf(was) == actionOf(step) && match(was, step) {
					pairs[i], taken[j] = was, true
				}
			}
		}
	}
	return pairs
}

var pinned = regexp.MustCompile(`@[0-9a-f]{40}$`)

// useClass is the class of a new action, or of a changed version of one. An
// action main already uses at that version is known. In a job with power it must
// be named by its commit too, since a version's name can be moved.
func (d workflowDiff) useClass(was, step yamlFields, power bool) WorkflowClass {
	action, uses := actionOf(step), value(step["uses"])
	switch {
	case was == nil && action == appTokenAction:
		return WorkflowPermissions
	case was == nil && slices.Contains(identityActions, action):
		return WorkflowCloudSignIn
	case was == nil && slices.Contains(publisherActions, action):
		return WorkflowPublisher
	case localUse(uses), d.actions[uses] && (!power || pinned.MatchString(uses)):
		return WorkflowOrdinary
	case was != nil && !power && laterRelease(value(was["uses"]), uses):
		return WorkflowOrdinary
	}
	return WorkflowAction
}

// scriptInput is an action's input that is usually run as code.
var scriptInput = regexp.MustCompile(`(?i)^(script|run|commands?|args|entrypoint|inlinescript)$`)

// withClass is the class of changed inputs to an action.
func (d workflowDiff) withClass(was, step yamlFields, power, tokenWrites bool, used map[string]bool) WorkflowClass {
	action := actionOf(step)
	before, now := mapping(was["with"]), mapping(step["with"])
	changed := changedKeys(before, now)
	switch {
	case action == appTokenAction:
		if was != nil && narrowsAppToken(before, now, changed) {
			return WorkflowOrdinary
		}
		return WorkflowPermissions
	case slices.Contains(identityActions, action):
		return WorkflowCloudSignIn
	case slices.Contains(publisherActions, action) && power:
		return WorkflowPublisher
	}
	class := dataClass(was["with"], step["with"])
	for _, key := range changed {
		switch {
		case localUse(action) && slices.ContainsFunc(contexts(value(now[key])), isOutsider):
			// The action may read an input in a script.
			class = firstClass(class, WorkflowExpression)
		case action == "actions/checkout" && key == "persist-credentials" && value(before[key]) == "false" && tokenWrites:
			class = firstClass(class, WorkflowGuard)
		case scriptInput.MatchString(key):
			class = firstClass(class, scriptClass(now[key], used))
		}
	}
	return class
}

// narrowsAppToken reports whether the changed inputs only lower what an App's
// token may do. One that names no permission has them all.
func narrowsAppToken(was, now yamlFields, changed []string) bool {
	names := func(with yamlFields) bool {
		return slices.ContainsFunc(slices.Collect(maps.Keys(with)), func(key string) bool { return strings.HasPrefix(key, "permission-") })
	}
	hadNamed := names(was)
	return names(now) && !slices.ContainsFunc(changed, func(key string) bool {
		return !strings.HasPrefix(key, "permission-") || was[key] == nil && hadNamed ||
			hadNamed && now[key] != nil && tokenLevel(now[key].Value) > tokenLevel(was[key].Value)
	})
}

// minutesClass is ordinary for a whole number of minutes GitHub allows, and for
// none, which means GitHub's own limit.
func minutesClass(n *yaml.Node) WorkflowClass {
	if n == nil {
		return WorkflowOrdinary
	}
	m, err := strconv.Atoi(n.Value)
	if n.Tag != "!!int" || err != nil || m < 1 || m > maxJobMinutes || n.Value[0] == '0' {
		return WorkflowSetting
	}
	return WorkflowOrdinary
}

// releaseRef is an action in a repository at a version such as v4 or 4.1.2. The
// major is at most three digits, so no abbreviated commit is one.
var releaseRef = regexp.MustCompile(`^[\w-]+/[\w./-]+@v?([0-9]{1,3})(?:\.([0-9]{1,4}))?(?:\.([0-9]{1,4}))?$`)

// laterRelease reports whether edited is a release of the same action no older
// than old. A name such as v4 resolves only in the action's own repository, while
// a commit can come from any fork of it. A move that adds parts waits: v7 may
// already be past v7.0.0.
func laterRelease(old, edited string) bool {
	from, to := releaseRef.FindStringSubmatch(old), releaseRef.FindStringSubmatch(edited)
	if from == nil || to == nil {
		return false
	}
	for i := 1; i < len(to) && to[i] != ""; i++ {
		if from[i] == "" {
			return false
		}
		a, _ := strconv.Atoi(from[i])
		b, _ := strconv.Atoi(to[i])
		if a != b {
			return b > a
		}
	}
	return true
}
