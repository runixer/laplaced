package calc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
)

const (
	// startupGrace is added to the program timeout for the worker's own
	// start (exec, Go runtime and package init) before it is killed.
	startupGrace = 2 * time.Second
	// maxWorkerOutput bounds what is read back from a worker; the engine
	// already truncates its output well below this.
	maxWorkerOutput = 1 << 20
	maxWorkerStderr = 8 << 10
)

// RunnerConfig configures the worker processes.
type RunnerConfig struct {
	// MaxParallel caps concurrently running workers across all replies.
	MaxParallel int
	// MemoryLimit is the worker's hard data-segment limit in bytes
	// (RLIMIT_DATA on Linux; not enforced elsewhere). Allocations beyond it
	// fail and end the worker, never the bot.
	MemoryLimit uint64
}

// Runner executes calculator programs in short-lived worker processes, one
// per call.
type Runner struct {
	cfg   RunnerConfig
	slots chan struct{}
}

// NewRunner validates the configuration. Call SelfTest before relying on it.
func NewRunner(cfg RunnerConfig) (*Runner, error) {
	if !hookInstalled {
		return nil, errors.New("calculator worker hook is not installed: main must call calc.RunWorkerIfRequested first")
	}
	if cfg.MaxParallel <= 0 {
		cfg.MaxParallel = 4
	}
	return &Runner{cfg: cfg, slots: make(chan struct{}, cfg.MaxParallel)}, nil
}

// SelfTest runs a trivial program in a worker, proving that re-execution,
// the memory limit and the protocol work in this environment.
func (r *Runner) SelfTest(ctx context.Context) error {
	res := r.execute(ctx, request{Code: "6 * 7", Limits: DefaultLimits()})
	if !res.OK || res.Output != "= 42" {
		return fmt.Errorf("calculator self-test failed: kind=%q output=%q", res.ErrorKind, res.Output)
	}
	return nil
}

func (r *Runner) execute(ctx context.Context, req request) Result {
	start := time.Now()
	res := r.run(ctx, req)
	res.Duration = time.Since(start)
	return res
}

func (r *Runner) run(ctx context.Context, req request) Result {
	l := req.Limits.withDefaults()
	req.Limits = l

	// Waiting for a slot counts against the call's own time budget.
	wait := time.NewTimer(l.Timeout)
	defer wait.Stop()
	select {
	case r.slots <- struct{}{}:
		defer func() { <-r.slots }()
	case <-wait.C:
		return Result{ErrorKind: KindTimeout, Output: "ERROR: the calculator is busy. Try once more, or answer without it and say the numbers were not machine-checked."}
	case <-ctx.Done():
		return Result{ErrorKind: KindTimeout, Output: "ERROR: calculation cancelled."}
	}

	input, err := json.Marshal(req)
	if err != nil {
		return crash("could not encode request")
	}
	cmd, err := workerCommand()
	if err != nil {
		return Result{ErrorKind: KindUnavailable, Output: unavailableText}
	}
	cmd.Env = workerEnvironment(l)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return crash("could not open worker stdin")
	}
	stdout := &capped{max: maxWorkerOutput}
	stderr := &capped{max: maxWorkerStderr}
	cmd.Stdout, cmd.Stderr = stdout, stderr

	// The request is written only after the memory limit is in place, so
	// no model-written code runs unconstrained.
	if err := cmd.Start(); err != nil {
		return Result{ErrorKind: KindUnavailable, Output: unavailableText}
	}
	if err := limitMemory(cmd.Process.Pid, r.cfg.MemoryLimit); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return Result{ErrorKind: KindUnavailable, Output: unavailableText}
	}

	// Written in the background so a worker that stops reading cannot
	// block the call past its deadline; a failed write shows up as the
	// worker exiting without a reply.
	go func() {
		_, _ = stdin.Write(input)
		_ = stdin.Close()
	}()

	var waitErr error
	done := make(chan struct{})
	go func() {
		waitErr = cmd.Wait()
		close(done)
	}()
	deadline := time.NewTimer(workerDeadline(l, len(req.History)))
	defer deadline.Stop()

	killed := false
	select {
	case <-done:
	case <-deadline.C:
		killed = true
	case <-ctx.Done():
		killed = true
	}
	if killed {
		_ = cmd.Process.Kill()
		<-done
		if ctx.Err() != nil {
			return Result{ErrorKind: KindTimeout, Output: "ERROR: calculation cancelled."}
		}
		return Result{ErrorKind: KindTimeout, Output: fmt.Sprintf("ERROR: calculation took longer than %s and was stopped. Use smaller numbers or fewer iterations.", l.Timeout)}
	}
	if stdout.overflow {
		return crash("reply too large")
	}
	return workerOutcome(waitErr, stdout.Bytes(), stderr.String(), l)
}

const unavailableText = "ERROR: the calculator could not start. Calculate carefully by hand and say the numbers were not machine-checked."

// workerOutcome turns a finished worker into a Result: its JSON reply, or a
// memory or crash error when it died.
func workerOutcome(waitErr error, stdout []byte, stderr string, l Limits) Result {
	if waitErr != nil {
		if isOutOfMemory(stderr) {
			return Result{ErrorKind: KindMemory, Output: fmt.Sprintf("ERROR: calculation used more than %d MB of memory and was stopped. Avoid building huge lists or strings.", l.MaxHeapGrowth>>20)}
		}
		return crash(fatalLine(stderr))
	}
	var res Result
	if err := json.Unmarshal(stdout, &res); err != nil {
		return crash("unreadable worker reply")
	}
	return res
}

// workerDeadline bounds one worker: replay of the reply's earlier programs
// (one shared timeout), the new program (its own timeout) and startup.
func workerDeadline(l Limits, history int) time.Duration {
	d := l.Timeout + startupGrace
	if history > 0 {
		d += l.Timeout
	}
	return d
}

func workerEnvironment(l Limits) []string {
	// A minimal environment: the worker needs no configuration, and the
	// bot's secrets must not reach a process that runs model-written code.
	// TZ keeps time.now() in the bot's zone.
	env := []string{
		workerEnv + "=1",
		"GOMAXPROCS=2",
		fmt.Sprintf("GOMEMLIMIT=%d", l.MaxHeapGrowth),
	}
	if tz, ok := os.LookupEnv("TZ"); ok {
		env = append(env, "TZ="+tz)
	}
	return env
}

func isOutOfMemory(stderr string) bool {
	// The Go runtime reports "out of memory"; the race detector's
	// allocator reports ENOMEM as "failed to allocate ... (errno: 12)".
	return strings.Contains(stderr, "out of memory") ||
		strings.Contains(stderr, "cannot allocate memory") ||
		strings.Contains(stderr, "errno: 12")
}

// fatalLine picks the Go runtime's "fatal error: ..." or "panic: ..." line.
func fatalLine(stderr string) string {
	for _, line := range strings.Split(stderr, "\n") {
		if strings.HasPrefix(line, "fatal error:") || strings.HasPrefix(line, "panic:") {
			return line
		}
	}
	return "worker exited unexpectedly"
}

func crash(detail string) Result {
	return Result{ErrorKind: KindCrash, Output: "ERROR: the calculation crashed (" + detail + "). Simplify the program."}
}

// capped collects at most max bytes and records whether more arrived. It
// deliberately has no ReadFrom: os/exec copies with io.Copy, which would
// use an embedded bytes.Buffer's ReadFrom and bypass the cap.
type capped struct {
	buf      []byte
	max      int
	overflow bool
}

// Write always reports the whole of p as consumed: a short write would
// make io.Copy stop and leave the worker blocked on a full pipe.
func (c *capped) Write(p []byte) (int, error) {
	keep := p
	if room := c.max - len(c.buf); len(keep) > room {
		c.overflow = true
		keep = keep[:max(room, 0)]
	}
	c.buf = append(c.buf, keep...)
	return len(p), nil
}

func (c *capped) Bytes() []byte  { return c.buf }
func (c *capped) String() string { return string(c.buf) }
