// Package calc is the sandboxed calculator behind the calculate tool: the
// model writes a short Starlark (Python dialect) program and gets back what
// it printed plus the value of its last expression.
//
// Programs run in a child process (the bot's own binary, re-executed in
// worker mode) with a hard memory limit and a kill deadline. In-process
// limits cannot be made sound: Starlark checks cancellation only between
// bytecode steps, so one builtin call (sum over a huge range, a giant list
// repeat) can run for minutes or allocate gigabytes, and a Go fatal error
// such as a stack overflow cannot be recovered. In the worker, the same
// failures only end the worker.
package calc

import (
	"context"
	"fmt"
	"time"
	"unicode/utf8"
)

// Error kinds reported in Result.ErrorKind. They are stable span attribute
// values: keep them short and do not rename.
const (
	KindSyntax      = "syntax"
	KindRuntime     = "runtime"
	KindTimeout     = "timeout"
	KindSteps       = "steps"
	KindMemory      = "memory"
	KindBudget      = "budget"
	KindTooLong     = "code_too_long"
	KindUnavailable = "unavailable"
	KindCrash       = "crash"
	KindReplay      = "replay"
)

// Limits bounds one Session. Zero fields fall back to DefaultLimits.
type Limits struct {
	MaxCalls       int           `json:"max_calls"`        // calculate calls allowed in one reply
	MaxSteps       uint64        `json:"max_steps"`        // Starlark execution steps per call
	Timeout        time.Duration `json:"timeout"`          // wall time per call
	MaxCodeChars   int           `json:"max_code_chars"`   // program size per call, in characters
	MaxOutputChars int           `json:"max_output_chars"` // result size per call, in characters
	MaxHeapGrowth  uint64        `json:"max_heap_growth"`  // worker heap growth before a graceful stop
}

// DefaultLimits are sized from a replay eval of real calculation turns: the
// largest program (a wholesale price table) printed ~6K characters and took
// far fewer than 100K steps; the hardest receipt puzzle drew up to six calls
// without a budget, so four keeps the reply moving.
func DefaultLimits() Limits {
	return Limits{
		MaxCalls:       4,
		MaxSteps:       2_000_000,
		Timeout:        3 * time.Second,
		MaxCodeChars:   8000,
		MaxOutputChars: 16000,
		MaxHeapGrowth:  256 << 20,
	}
}

func (l Limits) withDefaults() Limits {
	d := DefaultLimits()
	if l.MaxCalls <= 0 {
		l.MaxCalls = d.MaxCalls
	}
	if l.MaxSteps == 0 {
		l.MaxSteps = d.MaxSteps
	}
	if l.Timeout <= 0 {
		l.Timeout = d.Timeout
	}
	if l.MaxCodeChars <= 0 {
		l.MaxCodeChars = d.MaxCodeChars
	}
	if l.MaxOutputChars <= 0 {
		l.MaxOutputChars = d.MaxOutputChars
	}
	if l.MaxHeapGrowth == 0 {
		l.MaxHeapGrowth = d.MaxHeapGrowth
	}
	return l
}

// Result is the outcome of one calculate call.
type Result struct {
	// Output is the text handed back to the model: printed lines, then
	// "= <value>" for a trailing expression, or "ERROR: ..." with a hint.
	Output    string        `json:"output"`
	OK        bool          `json:"ok"`
	ErrorKind string        `json:"error_kind,omitempty"`
	Steps     int64         `json:"steps"`
	Duration  time.Duration `json:"duration"`
	CallIndex int           `json:"-"` // 1-based position within the session
	// Vars lists the variables kept for later calls, sorted.
	Vars []string `json:"vars,omitempty"`
}

// executor runs one program on top of the replayed history. Runner (child
// process) is the production implementation.
type executor interface {
	execute(ctx context.Context, req request) Result
}

// Session holds the state of one reply. Variables a successful call
// computed stay available to later calls: the worker replays the earlier
// successful programs (output discarded) before the new one, so no process
// outlives a call. Not safe for concurrent use; the tool loop dispatches
// calculate calls one at a time.
type Session struct {
	exec    executor
	limits  Limits
	history []string
	vars    []string
	calls   int
}

// NewSession starts an empty session for one reply. A nil runner yields a
// session whose every call reports the calculator as unavailable.
func NewSession(runner *Runner, limits Limits) *Session {
	s := &Session{limits: limits.withDefaults()}
	if runner != nil {
		s.exec = runner
	}
	return s
}

// Calls returns how many calls the session has run, including rejected ones.
func (s *Session) Calls() int { return s.calls }

// Variables lists the variables kept for later calls, sorted.
func (s *Session) Variables() []string { return s.vars }

// Run executes code in the session and returns the model-facing result.
func (s *Session) Run(ctx context.Context, code string) Result {
	s.calls++
	res := s.run(ctx, code)
	res.CallIndex = s.calls
	return res
}

func (s *Session) run(ctx context.Context, code string) Result {
	if s.exec == nil {
		return Result{ErrorKind: KindUnavailable, Output: "ERROR: the calculator is not available right now. Calculate carefully by hand and say the numbers were not machine-checked."}
	}
	if s.calls > s.limits.MaxCalls {
		return Result{ErrorKind: KindBudget, Output: fmt.Sprintf("ERROR: calculation limit for this reply reached (%d calls). Do not call calculate again: answer with the results you already have.", s.limits.MaxCalls)}
	}
	if n := len([]rune(code)); n > s.limits.MaxCodeChars {
		return Result{ErrorKind: KindTooLong, Output: fmt.Sprintf("ERROR: program too long (%d > %d characters). Compute only what the answer needs.", n, s.limits.MaxCodeChars)}
	}
	res := s.exec.execute(ctx, request{History: s.history, Code: code, Limits: s.limits})
	switch {
	case res.OK:
		s.history = append(s.history, code)
		s.vars = res.Vars
	case res.ErrorKind == KindReplay:
		// The worker said the variables are cleared; make that true, or
		// every later call would fail on the same replay.
		s.history, s.vars = nil, nil
	}
	res.Output = truncateRunes(res.Output, s.limits.MaxOutputChars)
	return res
}

// request is what the worker receives on stdin.
type request struct {
	History []string `json:"history"`
	Code    string   `json:"code"`
	Limits  Limits   `json:"limits"`
}

// truncateRunes cuts s to at most max characters, on a rune boundary,
// without converting the whole string.
func truncateRunes(s string, max int) string {
	if len(s) <= max || utf8.RuneCountInString(s) <= max {
		return s
	}
	const marker = "\n…(output truncated: print less)"
	keep := max - utf8.RuneCountInString(marker)
	if keep <= 0 {
		return marker[1:]
	}
	i := 0
	for n := 0; n < keep; n++ {
		_, size := utf8.DecodeRuneInString(s[i:])
		i += size
	}
	return s[:i] + marker
}
