package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

// defaultSetupTimeout bounds a checks file's setup command.
const defaultSetupTimeout = 10 * time.Minute

// setupOutputTail is how much of a failed setup command's output its error
// quotes, once control characters are out of the 4 KB kept to cut it from.
const setupOutputTail = 1 << 10

// exactAttributes keeps git from changing a file's bytes as it writes it. In a
// repository's info/attributes it outranks every .gitattributes.
const exactAttributes = "* -text -ident -filter -working-tree-encoding\n"

// SetupRunner runs a checks file's setup command once, to completion, over the
// files of commit. The folder it fills stays for the gates until remove is
// called; on an error nothing is left. It is ContainerChecks.RunSetup in
// production.
type SetupRunner func(ctx context.Context, commit string, setup SetupCommand) (remove func() error, err error)

// runSetup is d.Setup with an error that names the command and that no text the
// repository chose can make look like a transient fault.
func runSetup(ctx context.Context, d BuildDeps, commit string, setup SetupCommand) (remove func() error, err error) {
	err = errors.New("only the checks container can run it")
	if d.Setup != nil {
		remove, err = d.Setup(ctx, commit, setup)
	}
	if err != nil {
		return nil, errors.New(breakTransientMarkers(fmt.Sprintf("the setup command %q failed: %s",
			truncate(strings.Join(setup.Argv, " "), logErrorLimit), detail(err))))
	}
	return remove, nil
}

// RunSetup is a SetupRunner that runs the command in a hardened container of
// the checks image. It is the only container that runs a repository's command
// with a network, so its two mounts are all it can read: a copy of commit's
// files and the empty SetupDir.
func (c ContainerChecks) RunSetup(ctx context.Context, commit string, setup SetupCommand) (remove func() error, err error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if len(setup.Argv) == 0 {
		return nil, errors.New("it has no argv")
	}
	tmp, err := os.MkdirTemp("", "wingman-setup-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = removeTree(tmp) }()
	files := filepath.Join(tmp, "files")
	if err := exportCommit(ctx, c.GitCommonDir, commit, filepath.Join(tmp, "git"), files); err != nil {
		return nil, fmt.Errorf("copying the starting commit's files: %w", err)
	}

	remove = func() error { return removeTree(c.SetupDir) }
	if err := remove(); err != nil {
		return nil, fmt.Errorf("clearing the setup folder: %w", err)
	}
	if err := os.MkdirAll(c.SetupDir, 0o700); err != nil {
		return nil, err
	}
	if err := c.runSetupContainer(ctx, files, setup.Argv); err != nil {
		return nil, errors.Join(err, remove())
	}
	return remove, nil
}

// runSetupContainer runs argv over files under the setup's own time limit.
func (c ContainerChecks) runSetupContainer(ctx context.Context, files string, argv []string) error {
	limit := c.setupTimeout
	if limit <= 0 {
		limit = defaultSetupTimeout
	}
	sctx, cancel := context.WithTimeoutCause(ctx, limit, fmt.Errorf("it ran past %s", limit))
	defer cancel()
	name, err := containerName(checksContainerPrefix)
	if err != nil {
		return err
	}
	out := tailBuffer{limit: 4 * setupOutputTail}
	cmd := hardenedRunCommand(sctx, c.setupRun(name, files, argv))
	cmd.Stdout, cmd.Stderr = &out, &out
	if err = cmd.Run(); err == nil {
		return nil
	}
	if sctx.Err() != nil {
		err = context.Cause(sctx)
	}
	if text := printableTail(out.String(), setupOutputTail); text != "" {
		err = fmt.Errorf("%w: %s", err, text)
	}
	return err
}

// printableTail is the last n bytes of s without its control characters other
// than newline and tab.
func printableTail(s string, n int) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, s))
	return s[max(0, len(s)-n):]
}

// setupRun is the hardened container for the setup command, on docker's default
// network.
func (c ContainerChecks) setupRun(name, files string, argv []string) hardenedRun {
	return hardenedRun{
		Name: name,
		Mounts: []string{
			bindMount(files, containerWorkDir, true),
			bindMount(c.SetupDir, containerSetupDir, false),
		},
		Workdir: containerWorkDir,
		Env:     []string{"TMPDIR=/tmp", "HOME=" + containerSetupDir},
		Image:   c.Image,
		Argv:    argv,
	}
}

// withSetup is run with the setup command's folder as its read-only home, when
// ctx's checks file has a setup command.
func (c ContainerChecks) withSetup(ctx context.Context, run hardenedRun) hardenedRun {
	cfg := checksConfigFrom(ctx)
	if cfg == nil || cfg.Setup == nil {
		return run
	}
	run.Mounts = append(run.Mounts, bindMount(c.SetupDir, containerSetupDir, true))
	for i, kv := range run.Env {
		if strings.HasPrefix(kv, "HOME=") {
			run.Env[i] = "HOME=" + containerSetupDir
		}
	}
	return run
}

// exportCommit writes commit's files, as committed, into the new directory
// files, with no .git. It checks them out through a repository of its own at
// tmpGit, which borrows commonDir's objects and none of its configuration, so no
// filter runs. A symlink stays a link and a submodule is an empty directory.
func exportCommit(ctx context.Context, commonDir, commit, tmpGit, files string) error {
	bin, err := exec.LookPath("git")
	if err != nil {
		return fmt.Errorf("finding git: %w", err)
	}
	if err := os.Mkdir(files, 0o700); err != nil {
		return err
	}
	if _, err := runGit(ctx, bin, files, nil, "init", "--quiet", "--bare", "--template=", tmpGit); err != nil {
		return err
	}
	for name, content := range map[string]string{
		"objects/info/alternates": filepath.Join(commonDir, "objects") + "\n",
		"info/attributes":         exactAttributes,
	} {
		p := filepath.Join(tmpGit, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			return err
		}
	}
	for _, args := range [][]string{{"read-tree", commit}, {"checkout-index", "--all"}} {
		if _, err := runGit(ctx, bin, files, nil, append([]string{"--git-dir=" + tmpGit, "--work-tree=" + files}, args...)...); err != nil {
			return err
		}
	}
	return nil
}

// removeTree removes dir, first making its directories writable: a tool may
// leave read-only ones, as Go's module cache is.
func removeTree(dir string) error {
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			_ = os.Chmod(p, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}
