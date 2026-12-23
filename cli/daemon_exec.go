package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	specs "github.com/opencontainers/runtime-spec/specs-go"
)

// A daemonExec is a process that a client runs in a container beside its
// own, as docker exec does: crun exec in the container's guest.
type daemonExec struct {
	id     string
	c      *daemonContainer
	config container.ExecCreateRequest

	mu       sync.Mutex
	started  bool
	running  bool
	exitCode *int
	resize   chan specs.Box
	signals  chan string
	done     chan struct{}
}

func (d *daemon) createExec(w http.ResponseWriter, r *http.Request) error {
	c, err := d.findContainer(r.PathValue("id"))
	if err != nil {
		return err
	}
	var req container.ExecCreateRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	if len(req.Cmd) == 0 {
		return badRequest("No exec command specified")
	}
	c.mu.Lock()
	running := c.run != nil && c.run.guest != nil
	name := c.rec.Name
	c.mu.Unlock()
	if !running {
		return conflict("container %s is not running", name)
	}
	e := &daemonExec{id: randomID(), c: c, config: req, resize: make(chan specs.Box, 1), signals: make(chan string, 4), done: make(chan struct{})}
	d.mu.Lock()
	d.execs[e.id] = e
	d.mu.Unlock()
	c.mu.Lock()
	c.execIDs = append(c.execIDs, e.id)
	c.eventLocked(events.ActionExecCreate, "execID", e.id)
	c.mu.Unlock()
	writeJSON(w, http.StatusCreated, container.ExecCreateResponse{ID: e.id})
	return nil
}

func (d *daemon) findExec(id string) (*daemonExec, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if e, ok := d.execs[id]; ok {
		return e, nil
	}
	return nil, notFound("No such exec instance: %s", id)
}

// forgetExec drops an exec that has ended, some time after, as Docker does,
// so that its client can still inspect it.
func (d *daemon) forgetExec(e *daemonExec) {
	time.AfterFunc(5*time.Minute, func() {
		d.mu.Lock()
		delete(d.execs, e.id)
		d.mu.Unlock()
		c := e.c
		c.mu.Lock()
		c.execIDs = slices.DeleteFunc(c.execIDs, func(id string) bool { return id == e.id })
		c.mu.Unlock()
	})
}

// execProcess is the process of an exec: the container's, with the exec's
// command, and its user, its environment and its directory where it names
// them.
func execProcess(guest runningGuest, req container.ExecCreateRequest) (specs.Process, error) {
	p := guest.process()
	p.Args = slices.Clone(req.Cmd)
	p.Terminal = req.Tty
	p.ConsoleSize = nil
	if req.ConsoleSize != nil && req.ConsoleSize[0] > 0 && req.ConsoleSize[1] > 0 {
		p.ConsoleSize = &specs.Box{Height: req.ConsoleSize[0], Width: req.ConsoleSize[1]}
	}
	env := slices.Clone(p.Env)
	for _, entry := range req.Env {
		key, _, _ := strings.Cut(entry, "=")
		env = slices.DeleteFunc(env, func(e string) bool { k, _, _ := strings.Cut(e, "="); return k == key })
		env = append(env, entry)
	}
	if req.Tty && !slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(e, "TERM=") }) {
		env = append(env, "TERM=xterm")
	}
	p.Env = env
	if req.WorkingDir != "" {
		p.Cwd = req.WorkingDir
	}
	if req.User != "" {
		user, err := guest.user(req.User)
		if err != nil {
			return p, badRequest("%v", err)
		}
		p.User = user
		if p.Capabilities != nil {
			p.Capabilities = processCapabilities(user.UID, p.Capabilities.Bounding)
		}
	}
	if req.Privileged {
		p.Capabilities = processCapabilities(p.User.UID, allCapabilities)
		p.NoNewPrivileges = false
	}
	return p, nil
}

func (d *daemon) startExec(w http.ResponseWriter, r *http.Request) error {
	e, err := d.findExec(r.PathValue("id"))
	if err != nil {
		return err
	}
	var req container.ExecStartRequest
	if err := readJSON(r, &req); err != nil {
		return err
	}
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return conflict("Error: Exec command %s is already running", e.id)
	}
	e.started = true
	e.mu.Unlock()
	c := e.c
	c.mu.Lock()
	run := c.run
	c.mu.Unlock()
	if run == nil || run.guest == nil {
		e.finish(-1)
		return conflict("container %s is not running", c.id())
	}
	process, err := execProcess(run.guest, e.config)
	if err != nil {
		e.finish(-1)
		return err
	}
	if req.ConsoleSize != nil && req.ConsoleSize[0] > 0 && req.ConsoleSize[1] > 0 {
		process.ConsoleSize = &specs.Box{Height: req.ConsoleSize[0], Width: req.ConsoleSize[1]}
	}
	p := guestProcess{process: &process, resize: e.resize, signals: e.signals}
	p.started = func() {
		e.mu.Lock()
		e.running = true
		e.mu.Unlock()
		c.mu.Lock()
		c.eventLocked(events.ActionExecStart+events.Action(": "+strings.Join(e.config.Cmd, " ")), "execID", e.id)
		c.mu.Unlock()
	}
	if req.Detach {
		go func() {
			code, err := run.guest.exec(run.ctx, p)
			if err != nil {
				d.logf("exec in %s: %v", c.rec.Name, err)
			}
			e.finish(code)
		}()
		w.WriteHeader(http.StatusOK)
		return nil
	}
	tty := e.config.Tty
	conn, input, err := hijack(w, r, tty)
	if err != nil {
		e.finish(-1)
		return nil
	}
	defer conn.Close()
	stdout, stderr := streams(conn, tty)
	if e.config.AttachStdout {
		p.stdout = stdout
	}
	if e.config.AttachStderr {
		p.stderr = stderr
	}
	if e.config.AttachStdin {
		p.stdin = input
	}
	// The process ends when the client goes away, as it ends in Docker
	// when its streams close.
	ctx, cancel := context.WithCancel(run.ctx)
	defer cancel()
	code, err := run.guest.exec(ctx, p)
	if err != nil {
		if !errors.Is(err, errNotStarted) {
			d.logf("exec in %s: %v", c.rec.Name, err)
		}
		fmt.Fprintf(cmpWriter(p.stderr), "timmy: exec: %v\n", err)
		code = 126
	}
	e.finish(code)
	return nil
}

// finish records the exit status of an exec.
func (e *daemonExec) finish(code int) {
	e.mu.Lock()
	if e.exitCode != nil {
		e.mu.Unlock()
		return
	}
	e.exitCode, e.running = &code, false
	close(e.done)
	e.mu.Unlock()
	c := e.c
	c.mu.Lock()
	c.eventLocked(events.ActionExecDie, "execID", e.id, "exitCode", fmt.Sprint(code))
	c.mu.Unlock()
	c.d.forgetExec(e)
}

func (d *daemon) inspectExec(w http.ResponseWriter, r *http.Request) error {
	e, err := d.findExec(r.PathValue("id"))
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	cfg := e.config
	i := container.ExecInspectResponse{
		ID: e.id, Running: e.running, ExitCode: e.exitCode, ContainerID: e.c.id(), CanRemove: e.exitCode != nil,
		OpenStdin: cfg.AttachStdin, OpenStdout: cfg.AttachStdout, OpenStderr: cfg.AttachStderr,
		ProcessConfig: &container.ExecProcessConfig{Tty: cfg.Tty, Entrypoint: cfg.Cmd[0], Arguments: append([]string{}, cfg.Cmd[1:]...), User: cfg.User, Privileged: &cfg.Privileged},
	}
	writeJSON(w, http.StatusOK, i)
	return nil
}

func (d *daemon) resizeExec(w http.ResponseWriter, r *http.Request) error {
	e, err := d.findExec(r.PathValue("id"))
	if err != nil {
		return err
	}
	size, err := sizeParams(r)
	if err != nil {
		return err
	}
	sendSize(e.resize, size)
	w.WriteHeader(http.StatusOK)
	return nil
}

// The defaults of a health check, as Docker's.
const (
	healthInterval      = 30 * time.Second
	healthTimeout       = 30 * time.Second
	healthStartInterval = 5 * time.Second
	healthRetries       = 3
	healthLogEntries    = 5
	healthOutput        = 4096
)

// healthCommand is the process of a health check's test, or nil for none.
func healthCommand(test []string) []string {
	if len(test) == 0 {
		return nil
	}
	switch test[0] {
	case "CMD":
		return test[1:]
	case "CMD-SHELL":
		return []string{"/bin/sh", "-c", strings.Join(test[1:], " ")}
	}
	return nil
}

// checkHealth runs the health check of a container while its run lasts:
// its test, as an exec in the container, every interval, and in its start
// period every start interval. The container is healthy once a test
// succeeds, and unhealthy after as many failures in a row as it retries.
func (c *daemonContainer) checkHealth(run *containerRun, h container.HealthConfig) {
	command := healthCommand(h.Test)
	if len(command) == 0 {
		return
	}
	interval := cmp.Or(h.Interval, healthInterval)
	timeout := cmp.Or(h.Timeout, healthTimeout)
	startInterval := cmp.Or(h.StartInterval, healthStartInterval)
	retries := cmp.Or(h.Retries, healthRetries)
	began := time.Now()
	for {
		wait := interval
		if time.Since(began) < h.StartPeriod {
			wait = min(startInterval, interval)
		}
		select {
		case <-run.done:
			return
		case <-time.After(wait):
		}
		guest := run.guest
		if guest == nil {
			return
		}
		process, err := execProcess(guest, container.ExecCreateRequest{Cmd: command})
		if err != nil {
			return
		}
		result := &container.HealthcheckResult{Start: time.Now()}
		var output limitedBuffer
		output.max = healthOutput
		ctx, cancel := context.WithTimeout(run.ctx, timeout)
		signals := make(chan string, 1)
		stop := context.AfterFunc(ctx, func() { signals <- "SIGKILL" })
		code, err := guest.exec(ctx, guestProcess{process: &process, stdout: &output, stderr: &output, signals: signals})
		stop()
		timedOut := ctx.Err() == context.DeadlineExceeded
		cancel()
		result.End = time.Now()
		result.ExitCode, result.Output = code, output.String()
		switch {
		case timedOut:
			result.ExitCode, result.Output = -1, fmt.Sprintf("Health check exceeded timeout (%s)", timeout)
		case errors.Is(err, errNotStarted):
			return
		case err != nil:
			result.ExitCode, result.Output = -1, err.Error()
		}
		c.mu.Lock()
		if c.run != run || c.health == nil {
			c.mu.Unlock()
			return
		}
		health := c.health
		before := health.Status
		health.Log = append(health.Log, result)
		if len(health.Log) > healthLogEntries {
			health.Log = health.Log[len(health.Log)-healthLogEntries:]
		}
		if result.ExitCode == 0 {
			health.FailingStreak = 0
			health.Status = container.Healthy
		} else if time.Since(began) >= h.StartPeriod || health.Status != container.Starting {
			// A failure in the start period does not count.
			health.FailingStreak++
			if health.FailingStreak >= retries {
				health.Status = container.Unhealthy
			}
		}
		if health.Status != before {
			c.eventLocked(events.Action(string(events.ActionHealthStatus) + ": " + string(health.Status)))
			c.changedLocked()
		}
		c.mu.Unlock()
	}
}

// limitedBuffer keeps the first max bytes written to it.
type limitedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if room := b.max - b.buf.Len(); room > 0 {
		b.buf.Write(p[:min(len(p), room)])
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var _ io.Writer = (*limitedBuffer)(nil)
