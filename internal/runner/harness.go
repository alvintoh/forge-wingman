package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/alvintoh/forge-wingman/internal/providers"
)

// Profile is the behaviour an agent runs under: the build phase edits the
// worktree, the plan and review phases are restricted to reading it, and
// ProfileDiffReview answers from the prompt alone, with no tools and little
// thinking.
type Profile int

const (
	ProfileBuild Profile = iota
	ProfilePlan
	ProfileReview
	ProfileDiffReview
)

// Harness is one agent CLI a run can route a phase through, an adapter behind
// this interface alone.
type Harness interface {
	// Name is the key a plan's configuration selects the harness by.
	Name() string
	// Licence is the harness's own licence, recorded once beside its adapter.
	Licence() Licence
	// Capabilities is what the harness does on plan, each fact unconfirmed
	// until this adapter records it.
	Capabilities(plan string) providers.HarnessCapabilities
	// Agent returns the agent that runs profile p on model.
	Agent(p Profile, model string) Agent
	// Classify maps a failed run's stderr tail and exit error to an outcome for
	// the build path. A review uses ClassifyReport where the adapter has one.
	Classify(stderrTail string, exitErr error) (Outcome, StopReason)
	// Ready reports whether the run is configured to use the harness for plan,
	// nil when it is (AC7). A refusal is recorded as a missing credential, which
	// trips the dispatch breaker, so refuse only for want of a key.
	Ready(plan string) error
}

// Licence is what a harness's own CLI is licensed under, as the adapter that
// owns it records: an open-source harness any run may select, and a proprietary
// one only where the owner has opted it in on the plan (plan-optin -harness).
type Licence string

const (
	LicenceOpenSource  Licence = "open-source"
	LicenceProprietary Licence = "proprietary"
)

// HarnessOptIn reports whether the owner has opted harness in on plan, which a
// proprietary harness needs before selection may return it. Only the owner CLI
// records it (plan-optin), and only a process holding the plan record consults
// it: a harness order supplied with no resolver — every run job's — selects no
// proprietary harness at all.
type HarnessOptIn func(plan, harness string) bool

// harnessRegistration is one adapter's entry in the registry: its name, and how
// to build it from the environment. One registration serves every plan the
// configuration names the harness for, so the adapter resolves the plan, its
// key and its endpoint at run time rather than at registration.
type harnessRegistration struct {
	name  string
	build func(getenv func(string) string) Harness
}

var harnessRegistry []harnessRegistration

// registerHarness adds an adapter to the registry; each adapter calls it from
// its own init, so a vendor is named only in its adapter's file. A name
// registered twice panics.
func registerHarness(name string, build func(getenv func(string) string) Harness) {
	for _, r := range harnessRegistry {
		if r.name == name {
			panic(fmt.Sprintf("harness %q is registered twice", name))
		}
	}
	harnessRegistry = append(harnessRegistry, harnessRegistration{name: name, build: build})
}

// Harnesses returns the agent harnesses a run may route to, built from the
// environment.
func Harnesses(getenv func(string) string) []Harness {
	harnesses := make([]Harness, 0, len(harnessRegistry))
	for _, r := range harnessRegistry {
		harnesses = append(harnesses, r.build(getenv))
	}
	return harnesses
}

// HarnessSecrets are the credentials the harnesses hold, which a run checks
// against a branch before it is pushed: each configured plan's key secret.
func HarnessSecrets(getenv func(string) string) []string {
	plans := providers.Plans()
	secrets := make([]string, len(plans))
	for i, plan := range plans {
		secrets[i] = getenv(providers.KeySecret(plan))
	}
	return secrets
}

// knownHarness reports whether name is a registered harness, so a summary's
// step names a harness this runner could have run.
func knownHarness(name string) bool {
	for _, r := range harnessRegistry {
		if r.name == name {
			return true
		}
	}
	return false
}

// harnessOrder resolves a plan — a model id's prefix — to the harness names it
// runs through, in order: the default first, then the ordered fallbacks. It is
// providers.Harnesses in production, so a plan picks its harness by
// configuration, never by the model prefix.
type harnessOrder func(plan string) []string

// Router is an Agent that runs each attempt through the harness its model's
// plan selects, so one ordered model list can mix harnesses.
type Router struct {
	profile   Profile
	harnesses []Harness
	order     harnessOrder
	optIn     HarnessOptIn
	model     string
}

// NewRouter returns a router that runs profile through harnesses, selecting a
// model's harness from the plan its provider names.
func NewRouter(profile Profile, harnesses ...Harness) Router {
	return newRouter(providers.Harnesses, profile, harnesses...)
}

// newRouter is NewRouter with the plan-to-harness resolver supplied, so a test
// can route a plan without a providers.json entry.
func newRouter(order harnessOrder, profile Profile, harnesses ...Harness) Router {
	return Router{profile: profile, harnesses: harnesses, order: order}
}

// WithModel returns the router bound to run model.
func (r Router) WithModel(model string) Agent { r.model = model; return r }

// WithOptIn returns the router that consults optIn before it may select a
// harness, so a proprietary one runs only where the owner has opted it in. A
// router given none selects no proprietary harness, which is what a run job
// holds: it knows no plan record, and only the owner CLI records the consent.
func (r Router) WithOptIn(optIn HarnessOptIn) Router { r.optIn = optIn; return r }

// Run runs the router's profile through the harness the model's plan selects,
// refusing a model whose plan names no harness the run is configured for (AC7).
func (r Router) Run(ctx context.Context, dir, session, prompt, rules string, stdout, stderr io.Writer) error {
	h, err := pickHarness(r.harnesses, r.order, Provider(r.model), r.optIn)
	if err != nil {
		return err
	}
	return h.Agent(r.profile, r.model).Run(ctx, dir, session, prompt, rules, stdout, stderr)
}

// Classify classifies a failed run through the harness Run picked: a harness's
// readiness is fixed at construction, so picking again finds the fallback that
// ran when the default was not ready. When no harness was ready, Run failed
// before any ran, and the plan's first registered harness classifies it rather
// than a bare agent failure (AC3).
func (r Router) Classify(stderrTail string, exitErr error) (Outcome, StopReason) {
	h := r.classifyingHarness()
	if h == nil {
		return OutcomeAgentFailed, StopAgentExit
	}
	return h.Classify(stderrTail, exitErr)
}

// ClassifyReport classifies a failed review through the harness Run picked,
// when that harness reports from its own event stream or exit status. A harness
// with no such report leaves the review an ordinary failure rather than resting
// a merge on text a prompt or diff could print.
func (r Router) ClassifyReport(stdout string, exitErr error) (Outcome, StopReason) {
	if c, ok := r.classifyingHarness().(reportClassifier); ok {
		return c.ClassifyReport(stdout, exitErr)
	}
	return OutcomeAgentFailed, StopAgentExit
}

// classifyingHarness is the harness Run picked for the router's model, or the
// plan's first registered harness when none was ready, and nil when the plan
// registers none.
func (r Router) classifyingHarness() Harness {
	plan := Provider(r.model)
	h, err := pickHarness(r.harnesses, r.order, plan, r.optIn)
	if err != nil {
		h = routedHarness(r.harnesses, r.order, plan)
	}
	return h
}

// Gate reports whether the run is configured to use model, refusing one whose
// plan names no harness the run may run it through (AC7).
func (r Router) Gate(model string) error {
	_, err := pickHarness(r.harnesses, r.order, Provider(model), r.optIn)
	return err
}

// HarnessFor returns the harness the router runs model through — the plan's
// first harness that may run it, the same pick Run makes — or empty when the
// plan names no harness the run can use.
func (r Router) HarnessFor(model string) string {
	h, err := pickHarness(r.harnesses, r.order, Provider(model), r.optIn)
	if err != nil {
		return ""
	}
	return h.Name()
}

// pickHarness returns the first harness the plan names, in order, that may run
// it: one the run holds, licensed for this process and ready. A harness the plan
// has not opted in is passed over, so the plan's next harness runs in its place,
// and the first refusal is reported when none of them can (AC4).
func pickHarness(harnesses []Harness, order harnessOrder, plan string, optIn HarnessOptIn) (Harness, error) {
	names := order(plan)
	if len(names) == 0 {
		return nil, fmt.Errorf("no harness is configured for plan %q", plan)
	}
	var refused error
	for _, name := range names {
		h := harnessNamed(harnesses, name)
		if h == nil {
			continue
		}
		if err := licenceRefusal(h.Licence(), name, plan, optIn); err != nil {
			if refused == nil {
				refused = err
			}
			continue
		}
		if err := h.Ready(plan); err != nil {
			if refused == nil {
				refused = &harnessNotReadyError{Err: err}
			}
			continue
		}
		return h, nil
	}
	if refused != nil {
		return nil, refused
	}
	return nil, fmt.Errorf("plan %q names no configured harness", plan)
}

// licenceRefusal is the refusal a harness whose licence bars it from running
// plan here draws: an open-source harness always runs, and any other runs only
// where optIn says the owner has opted it in.
func licenceRefusal(licence Licence, harness, plan string, optIn HarnessOptIn) error {
	if licence == LicenceOpenSource {
		return nil
	}
	if optIn != nil && optIn(plan, harness) {
		return nil
	}
	licensed := string(licence)
	if licensed == "" {
		licensed = "not open-source"
	}
	return fmt.Errorf("harness %q is %s and plan %q has not opted it in (runner plan-optin -provider %s -harness %s)",
		harness, licensed, plan, plan, harness)
}

// harnessNotReadyError reports a plan whose registered harnesses all refused
// to run, carrying the first one's refusal.
type harnessNotReadyError struct {
	Err error
}

func (e *harnessNotReadyError) Error() string { return e.Err.Error() }

func (e *harnessNotReadyError) Unwrap() error { return e.Err }

// harnessNamed returns the harness with this name, if one is registered.
func harnessNamed(harnesses []Harness, name string) Harness {
	for _, h := range harnesses {
		if h.Name() == name {
			return h
		}
	}
	return nil
}

// routedHarness returns the first harness the plan names that is registered,
// ready or not.
func routedHarness(harnesses []Harness, order harnessOrder, plan string) Harness {
	for _, name := range order(plan) {
		if h := harnessNamed(harnesses, name); h != nil {
			return h
		}
	}
	return nil
}

// failureClassifier is implemented by an Agent that classifies its own
// failures, so the classification rules of each harness stay with it (AC3).
type failureClassifier interface {
	Classify(stderrTail string, exitErr error) (Outcome, StopReason)
}

// reportClassifier is implemented by an Agent whose harness can classify a
// failed review from its own report — a structured error event, or a documented
// limit exit status — so a merge may rest on it.
type reportClassifier interface {
	ClassifyReport(stdout string, exitErr error) (Outcome, StopReason)
}

// modelGate is implemented by an Agent that can veto a model before it runs.
type modelGate interface {
	Gate(model string) error
}

// harnessNamer is implemented by an Agent that routes a model through a harness
// and can name the one it picks, so a step and its phase's start line record
// which harness ran.
type harnessNamer interface {
	HarnessFor(model string) string
}

// agentBaseEnvNames are the variables every agent process inherits, before a
// harness adds its own; names ending in "_" are prefixes.
var agentBaseEnvNames = []string{
	"PATH", "HOME", "TMPDIR", "LANG", "CI", "USER", "SHELL",
	"GOROOT", "GOPATH", "GOMODCACHE", "GOCACHE", "GOTOOLCHAIN", "GOFLAGS",
	"LC_", "XDG_",
}

// filterEnv narrows environ to the variables named in allowed — a name in
// allowed ending in "_" matches any variable it prefixes.
func filterEnv(environ []string, allowed []string) []string {
	var env []string
	for _, kv := range environ {
		name, _, _ := strings.Cut(kv, "=")
		for _, a := range allowed {
			if name == a || (strings.HasSuffix(a, "_") && strings.HasPrefix(name, a)) {
				env = append(env, kv)
				break
			}
		}
	}
	return env
}

// agentKillGrace is an agent CLI's WaitDelay: how long Wait lets it linger once its context ends.
const agentKillGrace = 30 * time.Second

// runAgentCLI runs an agent CLI's cmd, as agentCommand prepared it, then hands
// its stdout to translate with the process's own exit error, even on a failure,
// so a failed run's usage and final text are still recorded.
//
// Output goes to files under scratch, not buffers: os/exec pipes any other
// writer, and a background child holding that pipe would stall Wait for the
// whole WaitDelay.
func runAgentCLI(cmd *exec.Cmd, scratch string, stderr io.Writer, translate func(stdout io.Reader, runErr error) error) error {
	frames, err := os.CreateTemp(scratch, "frames-*")
	if err != nil {
		return fmt.Errorf("agent output file: %w", err)
	}
	defer func() { _ = frames.Close(); _ = os.Remove(frames.Name()) }()
	cmd.Stdout = frames
	errFile, ok := stderr.(*os.File)
	if !ok {
		if errFile, err = os.CreateTemp(scratch, "stderr-*"); err != nil {
			return fmt.Errorf("agent output file: %w", err)
		}
		defer func() { _ = errFile.Close(); _ = os.Remove(errFile.Name()) }()
	}
	cmd.Stderr = errFile
	cmd.WaitDelay = agentKillGrace
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("agent run: %w", err)
	}
	runErr := cmd.Wait()
	killProcessGroup(cmd)
	if !ok {
		if _, err := errFile.Seek(0, io.SeekStart); err != nil {
			return fmt.Errorf("agent output file: %w", err)
		}
		if _, err := io.Copy(stderr, errFile); err != nil {
			return fmt.Errorf("agent stderr: %w", err)
		}
	}
	if _, err := frames.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("agent output file: %w", err)
	}
	if err := translate(frames, runErr); err != nil {
		return err
	}
	if runErr != nil {
		return fmt.Errorf("agent run: %w", runErr)
	}
	return nil
}

// repoPath names a path a tool touched as the repository sees it: an absolute
// path inside the agent's own directory becomes its relative form, and any
// other path is kept as the harness reported it.
func repoPath(dir, path string) string {
	if path == "" || !filepath.IsAbs(path) {
		return path
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return path
	}
	return rel
}

// writeAgentFile writes body to path, creating its directory, or removes path
// when body is empty, so a later round in the same HOME never inherits an
// earlier round's file.
func writeAgentFile(path, body string) error {
	if body == "" {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(body), 0o600)
}

// classifyMarkers classifies a failed run's stderr by the configured allowance
// and availability phrases (providers.json), falling back to the ordinary
// agent-failure classification. This is the build path's reading, where a
// failed model only advances the run to its fallback; a review's merge reads
// only the harness's own report, through reportClassifier.
func classifyMarkers(stderrTail string) (Outcome, StopReason) {
	lower := strings.ToLower(stderrTail)
	for _, marker := range providers.AllowanceMarkerPhrases() {
		if strings.Contains(lower, marker) {
			return OutcomeBudgetStop, StopAllowanceExhausted
		}
	}
	for _, marker := range providers.AvailabilityMarkers() {
		if strings.Contains(lower, marker) {
			return OutcomeInfraFailure, StopModelUnavailable
		}
	}
	return OutcomeAgentFailed, StopAgentExit
}
