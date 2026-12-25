package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"time"
)

// servicePostgres is the one service a checks file may list.
const servicePostgres = "postgres"

// postgresImage is Postgres 18.7 for amd64 and arm64.
const postgresImage = "postgres@sha256:5bf055c7e002b432aea71501b03b09c53097f68e4456a87529efb48637fae579"

// postgresPrefix begins every Postgres container's name, so one a killed job
// left can be found.
const postgresPrefix = "wingman-postgres-"

// testDatabaseURL reaches the server from a gate in its network namespace. It
// holds no password because nothing outside that namespace can connect.
const testDatabaseURL = "TEST_DATABASE_URL=postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable"

// The limits on starting Postgres. A round's budget covers both and still
// leaves one gate its whole defaultGateTimeout. The pull's covers every attempt.
const (
	postgresPullTimeout  = 5 * time.Minute
	postgresPullAttempts = 3
	postgresPullPause    = 5 * time.Second
	postgresReadyTimeout = 60 * time.Second
	postgresReadyPoll    = 200 * time.Millisecond
)

// postgresSettleTimeout is how long a server may neither accept a connection nor
// exit once a gate has failed.
const postgresSettleTimeout = 30 * time.Second

// postgresLogTail is how much of its output a server that failed reports.
const postgresLogTail = 1 << 10

// postgresScript creates a cluster in the container's memory and serves it on
// loopback. The host user has no entry in the image's /etc/passwd, which initdb
// refuses, so nss_wrapper gives initdb alone one.
const postgresScript = `set -e
printf 'postgres:x:%s:%s::/tmp:/bin/sh\n' "$(id -u)" "$(id -g)" > /tmp/passwd
printf 'postgres:x:%s:\n' "$(id -g)" > /tmp/group
set -- /usr/lib/*/libnss_wrapper.so
LD_PRELOAD="$1" NSS_WRAPPER_PASSWD=/tmp/passwd NSS_WRAPPER_GROUP=/tmp/group initdb -D /tmp/pg -U postgres -A trust
exec postgres -D /tmp/pg -c unix_socket_directories=/tmp -c listen_addresses=127.0.0.1`

// postgresOptions replaces the constants above where a field is set, for tests.
type postgresOptions struct {
	image                                                              string
	pullTimeout, pullPause, readyTimeout, settleTimeout, removeTimeout time.Duration
}

// withDefaults is o with every unset field at its constant.
func (o postgresOptions) withDefaults() postgresOptions {
	if o.image == "" {
		o.image = postgresImage
	}
	if o.pullTimeout <= 0 {
		o.pullTimeout = postgresPullTimeout
	}
	if o.pullPause <= 0 {
		o.pullPause = postgresPullPause
	}
	if o.readyTimeout <= 0 {
		o.readyTimeout = postgresReadyTimeout
	}
	if o.settleTimeout <= 0 {
		o.settleTimeout = postgresSettleTimeout
	}
	if o.removeTimeout <= 0 {
		o.removeTimeout = containerKillTimeout
	}
	return o
}

// postgres is one running server's container. A nil *postgres is a round that
// lists no service: its methods change nothing and report nothing.
type postgres struct {
	name   string
	opts   postgresOptions
	cancel context.CancelFunc
	// exited is closed once the container's docker client has ended, after
	// which output and exit may be read.
	exited chan struct{}
	output tailBuffer
	exit   error
	logs   *slog.Logger
}

// needsPostgres reports whether cfg lists postgres; a nil cfg lists nothing.
func needsPostgres(cfg *ChecksConfig) bool {
	return cfg != nil && slices.Contains(cfg.Services, servicePostgres)
}

// startService starts Postgres when ctx's checks file lists it, and returns nil
// when it does not.
func (c ContainerChecks) startService(ctx context.Context) (*postgres, error) {
	if !needsPostgres(checksConfigFrom(ctx)) {
		return nil, nil
	}
	return c.startPostgres(ctx)
}

// startPostgres runs a server in a container of its own and waits until it
// accepts connections. Every error names postgres and leaves no container; the
// caller owns stop otherwise.
func (c ContainerChecks) startPostgres(ctx context.Context) (*postgres, error) {
	opts := c.postgres.withDefaults()
	if err := checkPinnedImage(servicePostgres, opts.image); err != nil {
		return nil, err
	}
	if err := pullPostgres(ctx, opts); err != nil {
		return nil, err
	}
	name, err := containerName(postgresPrefix)
	if err != nil {
		return nil, err
	}
	// ctx ending must not end the server: a gate stopped at the round's deadline
	// would then look like one that lost its database.
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	logs := c.EgressLogs
	if logs == nil {
		logs = io.Discard
	}
	p := &postgres{name: name, opts: opts, cancel: cancel, exited: make(chan struct{}), output: tailBuffer{limit: postgresLogTail},
		logs: slog.New(slog.NewJSONHandler(logs, nil))}
	cmd := hardenedRunCommand(sctx, postgresRun(name, opts.image))
	cmd.Stdout, cmd.Stderr = &p.output, &p.output
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, fmt.Errorf("starting postgres: %w", err)
	}
	go func() {
		p.exit = cmd.Wait()
		close(p.exited)
	}()
	if err := c.awaitPostgres(ctx, p); err != nil {
		stopErr := p.stop(ctx)
		if out := strings.TrimSpace(p.output.String()); out != "" {
			err = fmt.Errorf("%w: %s", err, out)
		}
		return nil, errors.Join(err, stopErr)
	}
	return p, nil
}

// pullPostgres pulls the image when the host lacks it, trying again after a
// failure, under one limit of its own.
func pullPostgres(ctx context.Context, opts postgresOptions) error {
	pctx, cancel := context.WithTimeout(ctx, opts.pullTimeout)
	defer cancel()
	if docker(pctx, "image", "inspect", opts.image) == nil {
		return nil
	}
	var err error
	for attempt := 1; ; attempt++ {
		perr := docker(pctx, "pull", "--quiet", opts.image)
		switch {
		case perr == nil:
			return nil
		case ctx.Err() != nil:
			return fmt.Errorf("the round ended while the postgres image was being pulled: %w", ctx.Err())
		case pctx.Err() != nil:
			return errors.Join(fmt.Errorf("the postgres image was not pulled within %s: %w", opts.pullTimeout, pctx.Err()), err)
		}
		err = fmt.Errorf("pulling the postgres image: %w", perr)
		if attempt == postgresPullAttempts {
			return err
		}
		select {
		case <-time.After(opts.pullPause):
		case <-pctx.Done(): // the next pull fails at once and says why
		}
	}
}

// awaitPostgres waits until p accepts a connection, exits or runs out of time.
func (c ContainerChecks) awaitPostgres(ctx context.Context, p *postgres) error {
	if accepts, _ := c.postgresAccepts(ctx, p, p.opts.readyTimeout); accepts {
		return nil
	}
	switch {
	case p.hasExited():
		return fmt.Errorf("postgres exited before it accepted a connection (%s)", exitText(p.exit))
	case ctx.Err() != nil:
		return fmt.Errorf("the round ended while postgres was starting: %w", ctx.Err())
	default:
		return fmt.Errorf("postgres accepted no connection within %s", p.opts.readyTimeout)
	}
}

// postgresAccepts probes p until it accepts a connection, and is false once p
// exits, ctx ends or limit runs out. A probe docker cannot start, as when p's
// container is still being created or already gone, is one more that found no
// server; err is what docker said of the last one.
func (c ContainerChecks) postgresAccepts(ctx context.Context, p *postgres, limit time.Duration) (accepts bool, err error) {
	pctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	go func() {
		select {
		case <-p.exited:
			cancel()
		case <-pctx.Done():
		}
	}()
	for {
		_, _, failed, perr := c.runContainer(pctx, "pg_isready", func(name string) hardenedRun {
			return postgresProbeRun(name, p.name, p.opts.image)
		})
		if perr == nil && !failed {
			return true, nil
		}
		if pctx.Err() == nil {
			err = perr
		}
		select {
		case <-time.After(postgresReadyPoll):
		case <-pctx.Done():
			return false, err
		}
	}
}

// hasExited reports whether p's container has ended, so exit may be read.
func (p *postgres) hasExited() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

// postgresRun is the hardened container for the server. The tmpfs covers the
// volume the image declares, which docker would otherwise add as a writable one.
func postgresRun(name, image string) hardenedRun {
	return hardenedRun{
		Name:    name,
		Network: "none",
		Tmpfs:   []string{"/var/lib/postgresql"},
		Workdir: "/tmp",
		Image:   image,
		Argv:    []string{"sh", "-c", postgresScript},
	}
}

// postgresProbeRun is the hardened container for one readiness probe of server.
// It names the user because pg_isready, run by one with no passwd entry,
// otherwise gives up without trying to connect.
func postgresProbeRun(name, server, image string) hardenedRun {
	run := postgresRun(name, image)
	run.Network = "container:" + server
	run.Argv = []string{"pg_isready", "-h", "127.0.0.1", "-U", "postgres"}
	return run
}

// join is run moved into p's network namespace with the server's URL.
func (p *postgres) join(run hardenedRun) hardenedRun {
	if p == nil {
		return run
	}
	run.Network = "container:" + p.name
	run.Env = append(slices.Clone(run.Env), testDatabaseURL)
	return run
}

// lostPostgres is an error unless p still accepts connections, for a caller
// whose gate failed. A server shutting down refuses them while docker still
// lists its container, so a refusal is waited out until p accepts or exits.
// What the server printed goes to the job log alone: a branch can write there,
// and the text of an error decides whether a run is tried again.
func (c ContainerChecks) lostPostgres(ctx context.Context, p *postgres, gate string) error {
	if p == nil {
		return nil
	}
	accepts, err := c.postgresAccepts(context.WithoutCancel(ctx), p, p.opts.settleTimeout)
	switch {
	case accepts:
		return nil
	case p.hasExited():
		p.logs.Warn("postgresExited", "gate", gate, "exit", exitText(p.exit), "output", strings.ToValidUTF8(p.output.String(), "\uFFFD"))
		return fmt.Errorf("postgres had exited when gate %s failed (%s)", gate, exitText(p.exit))
	case err != nil:
		return fmt.Errorf("postgres neither accepted a connection nor exited within %s after gate %s failed: %w", p.opts.settleTimeout, gate, err)
	default:
		return fmt.Errorf("postgres neither accepted a connection nor exited within %s after gate %s failed", p.opts.settleTimeout, gate)
	}
}

// stop removes p's container, on a context of its own since ctx may have ended,
// and returns only once docker no longer lists it.
func (p *postgres) stop(ctx context.Context) error {
	if p == nil {
		return nil
	}
	p.cancel()
	<-p.exited
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), p.opts.removeTimeout)
	defer cancel()
	var last error
	for {
		// An rm racing docker's own --rm fails, so the listing decides.
		rmErr := docker(rctx, "rm", "--force", p.name)
		id, err := dockerOutput(rctx, "ps", "--all", "--quiet", "--filter", "name=^"+p.name+"$")
		if err == nil && strings.TrimSpace(id) == "" {
			return nil
		}
		if rctx.Err() == nil || last == nil {
			last = errors.Join(rmErr, err)
		}
		select {
		case <-rctx.Done():
			return fmt.Errorf("the postgres container %s was not removed: %w", p.name, last)
		case <-time.After(postgresReadyPoll):
		}
	}
}

// exitText is how a container's docker client ended.
func exitText(err error) string {
	var exit *exec.ExitError
	switch {
	case err == nil:
		return "exit status 0"
	case errors.As(err, &exit):
		return exit.Error()
	default:
		return err.Error()
	}
}

// tailBuffer keeps the last limit bytes written to it.
type tailBuffer struct {
	buf   []byte
	limit int
}

func (b *tailBuffer) String() string { return string(b.buf) }

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - b.limit; over > 0 {
		b.buf = slices.Delete(b.buf, 0, over)
	}
	return len(p), nil
}
