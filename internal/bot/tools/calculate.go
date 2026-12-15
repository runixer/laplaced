package tools

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/runixer/laplaced/internal/calc"
	"github.com/runixer/laplaced/internal/config"
)

// CalcLimits maps the calculator config onto calc limits. A nil config
// yields the calc package defaults.
func CalcLimits(cfg *config.Config) calc.Limits {
	if cfg == nil {
		return calc.Limits{}
	}
	c := cfg.Calculator
	return calc.Limits{
		MaxCalls: c.MaxCallsPerTurn,
		Timeout:  c.GetTimeout(),
		// The graceful in-worker stop sits at half the hard limit, so a
		// growing program usually ends with a clear error and its partial
		// output instead of hitting the hard wall.
		MaxHeapGrowth: c.GetMaxMemoryBytes() / 2,
	}
}

// StartCalcRunner builds the calculate tool's worker runner and proves it
// works with a self-test. When it cannot, the tool is dropped from
// cfg.Tools, so neither the tool schema nor the system prompt offers it.
// Must run before agents are built: both derive from cfg.Tools.
func StartCalcRunner(ctx context.Context, cfg *config.Config, logger *slog.Logger) *calc.Runner {
	if !cfg.ToolConfigured("calculate") {
		return nil
	}
	disable := func(err error) *calc.Runner {
		logger.Warn("calculate disabled: calculator worker not available", "error", err)
		cfg.DisableTool("calculate")
		return nil
	}
	runner, err := calc.NewRunner(calc.RunnerConfig{
		MaxParallel: cfg.Calculator.MaxParallel,
		MemoryLimit: cfg.Calculator.GetMaxMemoryBytes(),
	})
	if err != nil {
		return disable(err)
	}
	testCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := runner.SelfTest(testCtx); err != nil {
		return disable(err)
	}
	logger.Info("calculate enabled", "max_parallel", cfg.Calculator.MaxParallel, "max_memory_mb", cfg.Calculator.GetMaxMemoryBytes()>>20)
	return runner
}

// NewCalcSession starts the calculate session of one reply. Safe on a nil
// executor (yields a session that reports the calculator unavailable).
func (e *ToolExecutor) NewCalcSession() *calc.Session {
	if e == nil {
		return calc.NewSession(nil, calc.Limits{})
	}
	return calc.NewSession(e.calcRunner, CalcLimits(e.cfg))
}

// performCalculate runs the calculate tool: a short Starlark program the
// model wrote, executed in the reply's calc session.
//
// Program failures (syntax errors, limits, the call budget) come back as
// non-error Result content starting with "ERROR:", so the model reads the
// hint and fixes its code. A Go error would surface as a bare "Tool
// execution failed", which gives it nothing to fix. Go errors remain only
// for a missing code argument.
func (e *ToolExecutor) performCalculate(ctx context.Context, cc CallContext, args map[string]interface{}) (*Result, error) {
	code, _ := args["code"].(string)
	if strings.TrimSpace(code) == "" {
		return nil, fmt.Errorf("calculate: code argument is required")
	}

	session := cc.Calc
	if session == nil {
		session = e.NewCalcSession()
	}
	res := session.Run(ctx, code)

	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Bool("calc.ok", res.OK),
		attribute.String("calc.error_kind", res.ErrorKind),
		attribute.Int64("calc.steps", res.Steps),
		attribute.Int("calc.call_index", res.CallIndex),
		attribute.Int64("calc.duration_ms", res.Duration.Milliseconds()),
	)
	logArgs := []any{"ok", res.OK, "error_kind", res.ErrorKind, "steps", res.Steps,
		"call_index", res.CallIndex, "duration", res.Duration}
	if !res.OK {
		// One line only: the interpreter's message, not the program or its
		// output.
		logArgs = append(logArgs, "error", errorLine(res.Output))
	}
	e.logger.Info("calculate finished", logArgs...)

	return &Result{Content: res.Output}, nil
}

// errorLine picks the line that says what went wrong: the "Error..." line
// of a Starlark traceback, else the first line.
func errorLine(output string) string {
	lines := strings.Split(output, "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "Error") {
			return line
		}
	}
	return lines[0]
}
