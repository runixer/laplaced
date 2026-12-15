package calc

import (
	"context"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"go.starlark.net/resolve"
	"go.starlark.net/starlark"
	"go.starlark.net/syntax"
)

const resultVar = "__result__"

var fileOpts = &syntax.FileOptions{
	Set:             true,
	While:           true,
	TopLevelControl: true,
	GlobalReassign:  true,
}

// fStringRe recognizes a Python f-string once parsing has already failed:
// Starlark reads f"..." as an identifier followed by a string literal.
// A quote before the f means a one-letter string ('f'), not a prefix.
var fStringRe = regexp.MustCompile(`(^|[^\w'"])[fF]["']`)

// engine runs programs in the current process. It is what the worker uses;
// it must only run inside the worker, where a fatal error or runaway
// allocation ends the worker and not the bot.
type engine struct{}

func (engine) execute(ctx context.Context, req request) Result {
	start := time.Now()
	res := runProgram(ctx, req)
	res.Output = truncateRunes(res.Output, req.Limits.withDefaults().MaxOutputChars)
	res.Duration = time.Since(start)
	return res
}

func runProgram(ctx context.Context, req request) Result {
	l := req.Limits.withDefaults()
	out := newOutput(l.MaxOutputChars)
	globals := prelude(out)

	// Replay the reply's earlier successful programs to rebuild their
	// variables, on a thread of its own: the new program gets its full step
	// and time budget no matter how much history there is. Their output
	// was already shown, so it is discarded.
	out.mute = true
	funcs, err := replay(ctx, req.History, globals, l)
	if err != nil {
		return Result{ErrorKind: KindReplay, Output: "ERROR: could not restore variables from earlier calls (" + firstLine(err.Error()) + "). They are cleared: recompute everything you need in this call."}
	}
	out.mute = false

	f, err := fileOpts.Parse("calc", req.Code, 0)
	if err != nil {
		text := errorText(err.Error(), "")
		if fStringRe.MatchString(req.Code) {
			text += "\nHINT: if this is an f-string: f-strings are not supported; " + hintFString
		}
		return Result{ErrorKind: KindSyntax, Output: text}
	}
	captureTrailingExpr(f)

	thread := &starlark.Thread{Name: "calculate"}
	thread.SetMaxExecutionSteps(l.MaxSteps)
	runCtx, cancel := context.WithTimeout(ctx, l.Timeout)
	defer cancel()
	var reason cancelReason
	stopGuards := startGuards(runCtx, thread, l.MaxHeapGrowth, &reason)
	err = starlark.ExecREPLChunk(f, thread, globals)
	stopGuards()
	steps := clampSteps(thread.ExecutionSteps())
	printed := out.String()
	if err != nil {
		kind := classify(err, reason.get(), thread.ExecutionSteps() >= l.MaxSteps)
		text := errorText(describe(err, kind, l), printed)
		if hint := forgottenFuncHint(err, funcs); hint != "" {
			text += "\nHINT: " + hint
		}
		return Result{ErrorKind: kind, Output: text, Steps: steps}
	}

	value := globals[resultVar]
	delete(globals, resultVar)
	vars, _ := keepUserVars(globals)

	var b strings.Builder
	b.WriteString(printed)
	if value != nil && value != starlark.None {
		if b.Len() > 0 && !strings.HasSuffix(printed, "\n") {
			b.WriteByte('\n')
		}
		b.WriteString("= " + formatValue(value))
	}
	text := strings.TrimRight(b.String(), "\n")
	if text == "" {
		text = "(no output: print() the values you need or end the program with an expression)"
	}
	return Result{OK: true, Output: text, Steps: steps, Vars: vars}
}

// replay re-runs earlier programs into globals. Each of them already
// finished within the per-program step limit, so the step budget is that
// limit times the number of programs; wall time is one shared timeout
// (real programs take milliseconds). Returns the names of functions the
// history defined (they are not kept).
func replay(ctx context.Context, history []string, globals starlark.StringDict, l Limits) ([]string, error) {
	if len(history) == 0 {
		return nil, nil
	}
	n := uint64(len(history))
	thread := &starlark.Thread{Name: "replay"}
	thread.SetMaxExecutionSteps(l.MaxSteps * n)
	runCtx, cancel := context.WithTimeout(ctx, l.Timeout)
	defer cancel()
	var reason cancelReason
	stop := startGuards(runCtx, thread, l.MaxHeapGrowth, &reason)
	defer stop()
	var funcs []string
	for _, prev := range history {
		f, err := fileOpts.Parse("calc", prev, 0)
		if err == nil {
			err = starlark.ExecREPLChunk(f, thread, globals)
		}
		if err != nil {
			return nil, err
		}
		_, dropped := keepUserVars(globals)
		funcs = append(funcs, dropped...)
	}
	return funcs, nil
}

// forgottenFuncHint explains an undefined name that an earlier call
// defined as a function.
func forgottenFuncHint(err error, funcs []string) string {
	msg := err.Error()
	for _, name := range funcs {
		if strings.Contains(msg, "undefined: "+name) {
			return "functions are not kept between calls: define " + name + " again in this program."
		}
	}
	return ""
}

// keepUserVars drops everything but the program's own data from globals
// (prelude names it did not rebind, functions) and freezes the rest, so a
// later program that mutates a kept list and then fails cannot leave a
// half-done change behind. Functions are not kept: a function stays bound to
// the module it was defined in and would silently read stale variables.
// Returns the kept names, sorted, and the dropped function names.
//
// Functions nested in kept containers (a list of lambdas) are not found by
// this and keep their defining module's variables; that is rare enough in
// calculations to leave as is.
func keepUserVars(globals starlark.StringDict) (kept, funcs []string) {
	builtins := prelude(nil)
	for k, v := range globals {
		if b, isBuiltin := builtins[k]; isBuiltin && sameBuiltin(b, v) {
			continue
		}
		if _, isFunc := v.(*starlark.Function); isFunc {
			delete(globals, k)
			funcs = append(funcs, k)
			continue
		}
		v.Freeze()
		kept = append(kept, k)
	}
	sort.Strings(kept)
	return kept, funcs
}

// sameBuiltin reports whether v is still the prelude value b, i.e. the
// program did not rebind that name.
func sameBuiltin(b, v starlark.Value) bool {
	bb, ok1 := b.(*starlark.Builtin)
	vb, ok2 := v.(*starlark.Builtin)
	if ok1 && ok2 {
		return bb.Name() == vb.Name()
	}
	return b.Type() == "module" && v.Type() == "module" && b.String() == v.String()
}

// captureTrailingExpr turns a final bare expression into an assignment to
// resultVar, so "a + b" reports its value like a REPL would. A trailing
// print(...) is left alone: its output is already captured.
func captureTrailingExpr(f *syntax.File) {
	if len(f.Stmts) == 0 {
		return
	}
	es, ok := f.Stmts[len(f.Stmts)-1].(*syntax.ExprStmt)
	if !ok || isPrintCall(es.X) {
		return
	}
	f.Stmts[len(f.Stmts)-1] = &syntax.AssignStmt{
		Op:  syntax.EQ,
		LHS: &syntax.Ident{Name: resultVar, NamePos: syntax.Start(es)},
		RHS: es.X,
	}
}

func isPrintCall(e syntax.Expr) bool {
	call, ok := e.(*syntax.CallExpr)
	if !ok {
		return false
	}
	id, ok := call.Fn.(*syntax.Ident)
	return ok && id.Name == "print"
}

// clampSteps converts the interpreter's step counter for reporting.
func clampSteps(n uint64) int64 {
	if n > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(n)
}

type cancelReason struct {
	mu sync.Mutex
	v  string
}

func (r *cancelReason) set(v string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.v == "" {
		r.v = v
	}
}

func (r *cancelReason) get() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.v
}

func classify(err error, reason string, stepsExhausted bool) string {
	switch reason {
	case KindTimeout, KindMemory:
		return reason
	}
	var se syntax.Error
	var re resolve.ErrorList
	if errors.As(err, &se) || errors.As(err, &re) {
		return KindSyntax
	}
	if stepsExhausted {
		return KindSteps
	}
	return KindRuntime
}

func describe(err error, kind string, l Limits) string {
	switch kind {
	case KindTimeout:
		return fmt.Sprintf("calculation took longer than %s and was stopped", l.Timeout)
	case KindSteps:
		return "calculation took too many steps and was stopped (an endless loop?)"
	case KindMemory:
		return fmt.Sprintf("calculation used more than %d MB of memory and was stopped", l.MaxHeapGrowth>>20)
	}
	var ee *starlark.EvalError
	if errors.As(err, &ee) {
		return ee.Backtrace()
	}
	return err.Error()
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
