package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// ChecksConfigPath is the repository-relative path of the pre-PR gates file.
const ChecksConfigPath = ".wingman/checks.json"

// ChangesChecksConfig reports whether changed, a list of repository-relative
// paths, holds the checks file or puts something else in its place or its
// directory's, a commit LoadChecksConfig refuses.
func ChangesChecksConfig(changed []string) bool {
	return touchesPath(changed, ChecksConfigPath)
}

// maxChecksConfigBytes is the largest checks file the parser accepts.
const maxChecksConfigBytes = 16 << 10

// maxChecksGates is the most gates one checks file may name.
const maxChecksGates = 10

// maxGateArgv is the most strings one gate's argv may hold.
const maxGateArgv = 20

// maxGateArgChars is the longest string one gate's argv may hold, in characters.
const maxGateArgChars = 200

// gateNamePattern matches a checks file gate's name.
var gateNamePattern = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

// ErrChecksConfigInvalid reports a .wingman/checks.json this runner cannot use:
// over its size limit, malformed, carrying an unknown field, or breaking one of
// the gate limits.
var ErrChecksConfigInvalid = errors.New("checks-config-invalid")

// CheckGate is one gate a checks file names: the name a failure is reported
// under, the argv run as a list with no shell, and the directory it runs in.
type CheckGate struct {
	Name string   `json:"name"`
	Argv []string `json:"argv"`
	Dir  string   `json:"dir,omitempty"`
}

// ChecksConfig is the parsed .wingman/checks.json: the gates a build runs
// before its pull request opens, in their own order, and the services they need.
// With no Gates it changes none of the default ones, and holds only the lists
// and migrations folder that say what a change may merge or how it is read.
type ChecksConfig struct {
	Gates    []CheckGate `json:"gates"`
	Services []string    `json:"services,omitempty"`
	// Setup is the command that runs once before the build agent, nil for none.
	Setup *SetupCommand `json:"setup,omitempty"`
	// Protected are the paths a run may change only with the owner's review.
	Protected []string `json:"protected,omitempty"`
	// Migrations is the folder holding the repository's migrations, empty for none.
	Migrations string `json:"migrations,omitempty"`
	// HeldWorkflows are the workflow files only the owner may build, nil when the
	// file has no such list. With one, a build
	// may keep its edit of any other workflow file.
	HeldWorkflows []string `json:"held_workflows,omitempty"`
	// Format runs before Generate and each round of gates, nil for none.
	Format *FormatCommand `json:"format,omitempty"`
	// Generate runs before each round of gates, nil for none.
	Generate *GenerateCommand `json:"generate,omitempty"`
	// Generated match the files Generate may change and a plan need not name.
	Generated []string `json:"generated,omitempty"`
	// MergeChecks are the names of the repository's required checks.
	MergeChecks []string `json:"merge_checks,omitempty"`

	// fetchFor are gates that do not run but whose packages are fetched.
	fetchFor []CheckGate
	// beforeGates runs after the fetches, just before the first gate, if set.
	beforeGates func(context.Context) error
	// gateLimit bounds each gate below the runner's own limit, zero for none. A
	// gate it bounds is an error when docker cannot kill its container.
	gateLimit time.Duration
}

// SetupCommand is the command a checks file runs with a network before the
// build agent, to fetch what its gates need and no package manager covers.
type SetupCommand struct {
	Argv []string `json:"argv"`
}

func checksConfigErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrChecksConfigInvalid, fmt.Sprintf(format, args...))
}

type checksConfigContextKey struct{}

// withChecksConfig carries the parsed checks file to the check runner for one
// invocation, keeping CheckRunner's contract unchanged.
func withChecksConfig(ctx context.Context, cfg *ChecksConfig) context.Context {
	if cfg == nil {
		return ctx
	}
	return context.WithValue(ctx, checksConfigContextKey{}, cfg)
}

// checksConfigFrom returns the checks file withChecksConfig carried, nil when
// the starting commit has none.
func checksConfigFrom(ctx context.Context) *ChecksConfig {
	cfg, _ := ctx.Value(checksConfigContextKey{}).(*ChecksConfig)
	return cfg
}

// LoadChecksConfig reads .wingman/checks.json from repo's starting commit, HEAD,
// with git and parses it. It returns (nil, nil) when HEAD carries no such file.
// The file is read from HEAD, never the worktree, so an agent's branch cannot
// change the gates it is checked by.
func LoadChecksConfig(ctx context.Context, repo string) (*ChecksConfig, error) {
	return loadChecksConfig(ctx, repo, "HEAD")
}

// loadChecksConfig reads .wingman/checks.json from rev in repo, returning
// (nil, nil) when rev carries no such file.
func loadChecksConfig(ctx context.Context, repo, rev string) (*ChecksConfig, error) {
	bin, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("finding git: %w", err)
	}
	parent := path.Dir(ChecksConfigPath)
	entry, err := runGit(ctx, bin, repo, nil, "ls-tree", rev, "--", parent)
	if err != nil {
		return nil, fmt.Errorf("reading the starting commit's %s: %s", parent, detail(err))
	}
	fields := strings.Fields(string(entry))
	if len(fields) == 0 {
		return nil, nil
	}
	// Git lists nothing below a symlink, so the file would read as absent.
	if len(fields) < 2 || fields[1] != "tree" {
		return nil, checksConfigErr("%s is not a directory in the starting commit", parent)
	}
	present, err := runGit(ctx, bin, repo, nil, "ls-tree", "--name-only", rev, "--", ChecksConfigPath)
	if err != nil {
		return nil, fmt.Errorf("reading the starting commit's %s: %s", ChecksConfigPath, detail(err))
	}
	if strings.TrimSpace(string(present)) == "" {
		return nil, nil
	}
	kind, err := runGit(ctx, bin, repo, nil, "cat-file", "-t", rev+":"+ChecksConfigPath)
	if err != nil {
		return nil, fmt.Errorf("reading the starting commit's %s: %s", ChecksConfigPath, detail(err))
	}
	if t := strings.TrimSpace(string(kind)); t != "blob" {
		return nil, checksConfigErr("%s is a %s, not a file", ChecksConfigPath, t)
	}
	sizeOut, err := runGit(ctx, bin, repo, nil, "cat-file", "-s", rev+":"+ChecksConfigPath)
	if err != nil {
		return nil, fmt.Errorf("reading the starting commit's %s: %s", ChecksConfigPath, detail(err))
	}
	size, err := strconv.Atoi(strings.TrimSpace(string(sizeOut)))
	if err != nil {
		return nil, fmt.Errorf("reading the starting commit's %s size: %w", ChecksConfigPath, err)
	}
	if size > maxChecksConfigBytes {
		return nil, checksConfigErr("the file is %d bytes, over the %d-byte size limit", size, maxChecksConfigBytes)
	}
	raw, err := runGit(ctx, bin, repo, nil, "cat-file", "blob", rev+":"+ChecksConfigPath)
	if err != nil {
		return nil, fmt.Errorf("reading the starting commit's %s: %s", ChecksConfigPath, detail(err))
	}
	cfg, err := ParseChecksConfig(raw)
	if err != nil {
		return nil, err
	}
	if err := checkHeldWorkflowsExist(ctx, bin, repo, rev, cfg.HeldWorkflows); err != nil {
		return nil, err
	}
	return cfg, nil
}

// ParseChecksConfig validates and parses a checks file's bytes. It enforces
// every limit itself, whatever the caller checked before. JSON object keys are
// matched case-sensitively, so "Gates" or "Name" is an unknown field.
func ParseChecksConfig(raw []byte) (*ChecksConfig, error) {
	if len(raw) > maxChecksConfigBytes {
		return nil, checksConfigErr("the file is %d bytes, over the %d-byte size limit", len(raw), maxChecksConfigBytes)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var top map[string]json.RawMessage
	if err := dec.Decode(&top); err != nil {
		return nil, checksConfigErr("invalid JSON: %v", err)
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, checksConfigErr("trailing data after the JSON object")
	}
	if top == nil {
		return nil, checksConfigErr("invalid JSON: the checks file must be an object")
	}
	if k := repeatedField(raw); k != "" {
		return nil, checksConfigErr("field %q is repeated", k)
	}
	for k := range top {
		switch k {
		case "gates", "services", "setup", "protected", "migrations", "held_workflows", "merge_checks", "format", "generate", "generated":
		default:
			return nil, checksConfigErr("unknown field %q", k)
		}
	}
	cfg := &ChecksConfig{}
	if raw, ok := top["gates"]; ok {
		gates, err := parseGates(raw)
		if err != nil {
			return nil, err
		}
		cfg.Gates = gates
	}
	for _, k := range []string{"services", "setup", "format", "generate"} {
		if _, ok := top[k]; ok && !hasConfiguredGates(cfg) {
			return nil, checksConfigErr("%s needs gates; the default gates run as they do with no file", k)
		}
	}
	if raw, ok := top["services"]; ok {
		services, err := parseServices(raw)
		if err != nil {
			return nil, err
		}
		cfg.Services = services
	}
	if raw, ok := top["setup"]; ok {
		argv, err := parseCommand("setup", raw)
		if err != nil {
			return nil, err
		}
		cfg.Setup = &SetupCommand{Argv: argv}
	}
	if raw, ok := top["format"]; ok {
		argv, err := parseCommand("format", raw)
		if err != nil {
			return nil, err
		}
		cfg.Format = &FormatCommand{Argv: argv}
	}
	if raw, ok := top["generate"]; ok {
		argv, err := parseCommand("generate", raw)
		if err != nil {
			return nil, err
		}
		cfg.Generate = &GenerateCommand{Argv: argv}
	}
	if raw, ok := top["generated"]; ok {
		generated, err := parseGenerated(raw)
		if err != nil {
			return nil, err
		}
		cfg.Generated = generated
	}
	if cfg.Generate != nil && len(cfg.Generated) == 0 {
		return nil, checksConfigErr("generate needs a generated list naming what it may change")
	}
	if raw, ok := top["protected"]; ok {
		protected, err := parseProtected(raw)
		if err != nil {
			return nil, err
		}
		cfg.Protected = protected
	}
	if raw, ok := top["migrations"]; ok {
		dir, err := parseMigrations(raw)
		if err != nil {
			return nil, err
		}
		cfg.Migrations = dir
	}
	if raw, ok := top["held_workflows"]; ok {
		held, err := parseHeldWorkflows(raw)
		if err != nil {
			return nil, err
		}
		cfg.HeldWorkflows = held
	}
	if raw, ok := top["merge_checks"]; ok {
		checks, err := parseMergeChecks(raw)
		if err != nil {
			return nil, err
		}
		cfg.MergeChecks = checks
	}
	return cfg, nil
}

// parseMigrations reads a checks file's migrations folder.
func parseMigrations(raw json.RawMessage) (string, error) {
	var dir string
	if err := json.Unmarshal(raw, &dir); err != nil {
		return "", checksConfigErr("migrations: %v", err)
	}
	clean, err := cleanListedPath(dir, maxProtectedPathChars)
	if err != nil {
		return "", checksConfigErr("migrations %v", err)
	}
	if clean == "." {
		return "", checksConfigErr("migrations must name a folder inside the repository, not the repository root")
	}
	return clean, nil
}

// parseGates reads a checks file's gates list, which when present holds at least
// one gate.
func parseGates(raw json.RawMessage) ([]CheckGate, error) {
	var entries []json.RawMessage
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, checksConfigErr("gates: %v", err)
	}
	if len(entries) < 1 || len(entries) > maxChecksGates {
		return nil, checksConfigErr("gates must hold 1 to %d entries, got %d", maxChecksGates, len(entries))
	}
	gates := make([]CheckGate, 0, len(entries))
	names := make(map[string]bool, len(entries))
	for i, entry := range entries {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(entry, &fields); err != nil {
			return nil, checksConfigErr("gate %d: invalid JSON: %v", i, err)
		}
		if fields == nil {
			return nil, checksConfigErr("gate %d must be an object", i)
		}
		for k := range fields {
			switch k {
			case "name", "argv", "dir":
			default:
				return nil, checksConfigErr("gate %d: unknown field %q", i, k)
			}
		}
		var name string
		if v, ok := fields["name"]; ok {
			if err := json.Unmarshal(v, &name); err != nil {
				return nil, checksConfigErr("gate %d: name: %v", i, err)
			}
		}
		if !gateNamePattern.MatchString(name) {
			return nil, checksConfigErr("gate %d name %q must match ^[a-z0-9-]{1,40}$", i, name)
		}
		if name == gateGenerate || name == gateNone || name == gateUnnamed || name == gateUnfinished {
			return nil, checksConfigErr("gate %d is named %q, which is a reserved name", i, name)
		}
		if names[name] {
			return nil, checksConfigErr("gate %q name is repeated; every gate name must be unique", name)
		}
		names[name] = true
		argv, err := parseArgv(fmt.Sprintf("gate %q", name), fields["argv"])
		if err != nil {
			return nil, err
		}
		dir := "."
		if v, ok := fields["dir"]; ok {
			var dp *string
			if err := json.Unmarshal(v, &dp); err != nil {
				return nil, checksConfigErr("gate %q: dir: %v", name, err)
			}
			if dp != nil {
				clean, err := checkGateDir(*dp)
				if err != nil {
					return nil, checksConfigErr("gate %q dir: %v", name, err)
				}
				dir = clean
			}
		}
		gates = append(gates, CheckGate{Name: name, Argv: argv, Dir: dir})
	}
	return gates, nil
}

// parseArgv reads owner's argv, whose absence, a nil raw, is an empty one.
func parseArgv(owner string, raw json.RawMessage) ([]string, error) {
	var argv []string
	if raw != nil {
		if err := json.Unmarshal(raw, &argv); err != nil {
			return nil, checksConfigErr("%s: argv: %v", owner, err)
		}
	}
	if len(argv) < 1 || len(argv) > maxGateArgv {
		return nil, checksConfigErr("%s argv holds %d strings, want 1 to %d", owner, len(argv), maxGateArgv)
	}
	for j, a := range argv {
		if n := utf8.RuneCountInString(a); n < 1 || n > maxGateArgChars {
			return nil, checksConfigErr("%s argv[%d] is %d characters, want 1 to %d", owner, j, n, maxGateArgChars)
		}
		if strings.ContainsRune(a, 0) {
			return nil, checksConfigErr("%s argv[%d] holds a NUL character", owner, j)
		}
	}
	return argv, nil
}

// parseCommand reads owner's command, an object whose argv has a gate's limits.
func parseCommand(owner string, raw json.RawMessage) ([]string, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, checksConfigErr("%s: %v", owner, err)
	}
	if fields == nil {
		return nil, checksConfigErr("%s must be an object", owner)
	}
	for k := range fields {
		if k != "argv" {
			return nil, checksConfigErr("%s: unknown field %q", owner, k)
		}
	}
	return parseArgv(owner, fields["argv"])
}

// parseServices reads a checks file's services list, which may hold postgres once.
func parseServices(raw json.RawMessage) ([]string, error) {
	var services []string
	if err := json.Unmarshal(raw, &services); err != nil {
		return nil, checksConfigErr("services: %v", err)
	}
	if services == nil {
		return nil, checksConfigErr("services must be a list")
	}
	for i, s := range services {
		if s != servicePostgres {
			return nil, checksConfigErr("services holds %q, want only %q", s, servicePostgres)
		}
		if i > 0 {
			return nil, checksConfigErr("services holds %q twice", s)
		}
	}
	return services, nil
}

// checkGateDir validates a gate's dir as a relative path inside the repository
// and returns it cleaned with forward slashes.
func checkGateDir(dir string) (string, error) {
	if dir == "" || strings.ContainsRune(dir, 0) {
		return "", fmt.Errorf("%q must be a non-empty relative path", dir)
	}
	slashed := strings.ReplaceAll(dir, "\\", "/")
	if path.IsAbs(slashed) || filepath.IsAbs(dir) {
		return "", fmt.Errorf("%q must be relative", dir)
	}
	clean := path.Clean(slashed)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%q stays outside the repository", dir)
	}
	return clean, nil
}

// runnable reports a config a runner cannot use: no gate, or a gate with no
// argv. The parser refuses the second, and hasConfiguredGates keeps the first out.
func (c *ChecksConfig) runnable() error {
	if len(c.Gates) == 0 {
		return errors.New("the checks file names no gate")
	}
	for _, g := range c.Gates {
		if len(g.Argv) == 0 {
			return fmt.Errorf("gate %s has no argv", g.Name)
		}
	}
	return nil
}

// hasConfiguredGates reports whether cfg changes the gates. The parser refuses
// services, setup, format and generate without gates, so a file it is false for
// runs every check exactly as no file does.
func hasConfiguredGates(cfg *ChecksConfig) bool { return cfg != nil && len(cfg.Gates) > 0 }

// safeGateDir is gateDir's path under root, or an error the build agent can act
// on when any part of it is missing, a symlink or not a directory. A symlink is
// refused wherever it points: outside, it would run the gate on a directory the
// branch chose; inside, it would run it on other code than the file names.
func safeGateDir(root, gateDir string) (string, error) {
	clean, err := checkGateDir(gateDir)
	if err != nil {
		return "", fmt.Errorf("the gate's dir %w", err)
	}
	work, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	if clean == "." {
		return work, nil
	}
	for part := range strings.SplitSeq(clean, "/") {
		work = filepath.Join(work, part)
		info, err := os.Lstat(work)
		problem := ""
		switch {
		case errors.Is(err, os.ErrNotExist):
			problem = "is missing"
		case err != nil:
			problem = "cannot be read"
		case info.Mode()&os.ModeSymlink != 0:
			problem = "is or passes through a symlink"
		case !info.IsDir():
			problem = "is not a directory"
		default:
			continue
		}
		return "", fmt.Errorf("the gate's dir %q %s on this branch: restore it as a real directory", gateDir, problem)
	}
	return work, nil
}
