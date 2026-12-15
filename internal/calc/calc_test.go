package calc

import (
	"context"
	"errors"
	"io"
	"math"
	"os"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMain(m *testing.M) {
	// The test binary doubles as the calculator worker for Runner tests.
	RunWorkerIfRequested()
	os.Exit(m.Run())
}

// inProcess returns a session running the engine in the test process: fast,
// for behavior that cannot crash or hang the process.
func inProcess(limits Limits) *Session {
	s := NewSession(nil, limits)
	s.exec = engine{}
	return s
}

func run(t *testing.T, code string) Result {
	t.Helper()
	return inProcess(Limits{}).Run(context.Background(), code)
}

func newTestRunner(t *testing.T, memory uint64) *Runner {
	t.Helper()
	r, err := NewRunner(RunnerConfig{MaxParallel: 2, MemoryLimit: memory})
	require.NoError(t, err)
	return r
}

func TestRun_Output(t *testing.T) {
	tests := []struct {
		name string
		code string
		want string
	}{
		{"trailing expression", "1 + 2", "= 3"},
		{"float noise trimmed", "print(1101.18 + 1548.40)", "2649.58"},
		{"float division", "7 / 2", "= 3.5"},
		{"print then expression", "x = 10\nprint('x', x)\nx * 2", "x 10\n= 20"},
		{"trailing print not doubled", "print(5)", "5"},
		{"none result hidden", "x = 1\nNone", "(no output: print() the values you need or end the program with an expression)"},
		{"sum with start", "sum([1, 2, 3], 10)", "= 16"},
		{"sum floats", "sum([0.1, 0.2])", "= 0.3"},
		{"round half up money", "round(2.675, 2)", "= 2.68"},
		{"round half up int", "round(2.5)", "= 3"},
		{"round negative half", "round(-2.5)", "= -3"},
		{"round to hundreds", "round(1250, -2)", "= 1300"},
		{"pow int exact", "pow(2, 10)", "= 1024"},
		{"pow float", "pow(1.1, 2)", "= 1.21"},
		{"fmt two decimals", "fmt(2649.5799999999995)", "= 2649.58"},
		{"fmt zero decimals", "fmt(980.5, 0)", "= 981"},
		{"pct", "pct(10000, 15)", "= 1500"},
		{"hm difference", "hm('21:15') - hm('19:00')", "= 135"},
		{"hm dot separator", "hm('7.05')", "= 425"},
		{"hm_str", "hm_str(215)", "= 3:35"},
		{"hm_str negative", "hm_str(-90)", "= -1:30"},
		{"days", "days('2026-01-01', '2026-03-01')", "= 59"},
		{"distribute", "distribute(24, 5)", "= [5, 5, 5, 5, 4]"},
		{"math module", "math.sqrt(16)", "= 4"},
		{"list of strings quoted", "['a', 1.5]", "= [\"a\", 1.5]"},
		{"dict", "{'beer': 7800}", "= {\"beer\": 7800}"},
		{"while loop", "i = 0\nwhile i < 3:\n    i += 1\ni", "= 3"},
		{"top-level for", "t = 0\nfor x in [1, 2]:\n    t += x\nt", "= 3"},
		{"percent format", "'%d rub' % 5", "= 5 rub"},
		{"print sep", "print(1, 2, sep=';')", "1;2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.code)
			require.True(t, res.OK, res.Output)
			assert.Empty(t, res.ErrorKind)
			assert.Equal(t, tt.want, res.Output)
			assert.Equal(t, 1, res.CallIndex)
		})
	}
}

func TestRun_Errors(t *testing.T) {
	tests := []struct {
		name     string
		code     string
		kind     string
		contains []string
	}{
		{"power operator", "2 ** 3", KindSyntax, []string{"pow(x, y)"}},
		{"import", "import math", KindSyntax, []string{"No imports"}},
		{"printf precision", "'%.2f' % 1.5", KindRuntime, []string{"fmt(x, 2)"}},
		{"f-string", "x = 1\nprint(f'{x}')", KindSyntax, []string{"f-strings", "fmt(x, 2)"}},
		{"undefined name", "y + 1", KindSyntax, []string{"undefined: y"}},
		{"division by zero", "1 / 0", KindRuntime, []string{"division by zero"}},
		{"recursion off", "def f(n):\n    return f(n - 1)\nf(3)", KindRuntime, []string{"use a loop"}},
		{"bad hm", "hm('25 minutes')", KindRuntime, []string{"HH:MM"}},
		{"distribute too many parts", "distribute(1, 100000)", KindRuntime, []string{"parts must be"}},
		{"pow exponent cap", "pow(10, 1000)", KindRuntime, []string{"too large"}},
		{"partial output kept", "print('a', 1)\n1 / 0", KindRuntime, []string{"OUTPUT BEFORE THE ERROR:\na 1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.code)
			assert.False(t, res.OK)
			assert.Equal(t, tt.kind, res.ErrorKind, res.Output)
			assert.True(t, strings.HasPrefix(res.Output, "ERROR: "), res.Output)
			for _, c := range tt.contains {
				assert.Contains(t, res.Output, c)
			}
		})
	}
}

func TestRun_FStringHintDoesNotMisfire(t *testing.T) {
	// A missing comma gives the same parser error an f-string does; the
	// hint must not claim f-strings are the problem.
	res := run(t, "print('a' 'b' x)")
	assert.False(t, res.OK)
	assert.NotContains(t, res.Output, "f-strings")

	// Identifiers ending in f before a string are not f-strings.
	res = run(t, "elf = 'x'\nif elf == 'x':\n    print('ok')")
	require.True(t, res.OK, res.Output)
	assert.Equal(t, "ok", res.Output)
}

func TestSession_KeepsVariablesAcrossCalls(t *testing.T) {
	s := inProcess(Limits{})
	ctx := context.Background()

	first := s.Run(ctx, "total = 10000\ntips = pct(total, 15)\nitems = [1, 2]")
	require.True(t, first.OK, first.Output)
	assert.Equal(t, []string{"items", "tips", "total"}, s.Variables())

	second := s.Run(ctx, "total + tips")
	require.True(t, second.OK, second.Output)
	assert.Equal(t, "= 11500", second.Output)
	assert.Equal(t, 2, second.CallIndex)

	// Values from earlier calls are frozen; the hint says how to copy.
	third := s.Run(ctx, "items.append(3)")
	assert.False(t, third.OK)
	assert.Contains(t, third.Output, "list(items)")

	fourth := s.Run(ctx, "items = list(items)\nitems.append(3)\nitems")
	require.True(t, fourth.OK, fourth.Output)
	assert.Equal(t, "= [1, 2, 3]", fourth.Output)
}

func TestSession_FailedRunDoesNotLeak(t *testing.T) {
	s := inProcess(Limits{})
	ctx := context.Background()
	res := s.Run(ctx, "leaked = 1\n1 / 0")
	require.False(t, res.OK)
	assert.Empty(t, s.Variables())
}

func TestSession_RebindingBuiltinIsKept(t *testing.T) {
	s := inProcess(Limits{})
	ctx := context.Background()
	require.True(t, s.Run(ctx, "sum = 5").OK)
	assert.Equal(t, []string{"sum"}, s.Variables())
	res := s.Run(ctx, "sum + 1")
	require.True(t, res.OK, res.Output)
	assert.Equal(t, "= 6", res.Output)
}

func TestSession_CallBudget(t *testing.T) {
	s := inProcess(Limits{MaxCalls: 2})
	ctx := context.Background()
	assert.True(t, s.Run(ctx, "1").OK)
	assert.True(t, s.Run(ctx, "2").OK)
	res := s.Run(ctx, "3")
	assert.False(t, res.OK)
	assert.Equal(t, KindBudget, res.ErrorKind)
	assert.Contains(t, res.Output, "Do not call calculate again")
	assert.Equal(t, 3, s.Calls())
}

func TestRun_Limits(t *testing.T) {
	tests := []struct {
		name   string
		limits Limits
		code   string
		kind   string
	}{
		{"endless loop hits step cap", Limits{MaxSteps: 10_000}, "while True:\n    pass", KindSteps},
		{"endless loop hits timeout", Limits{MaxSteps: 1 << 62, Timeout: 50 * time.Millisecond}, "while True:\n    pass", KindTimeout},
		{"code too long", Limits{MaxCodeChars: 10}, "x = 1234567890", KindTooLong},
		{"single huge repeat rejected", Limits{}, "s = 'a' * 2000000000", KindRuntime},
		{"doubling loop hits memory guard", Limits{MaxHeapGrowth: 32 << 20, MaxSteps: 1 << 62, Timeout: 20 * time.Second}, "s = 'a' * 1000000\nwhile True:\n    s = s + s", KindMemory},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := inProcess(tt.limits).Run(context.Background(), tt.code)
			assert.False(t, res.OK)
			assert.Equal(t, tt.kind, res.ErrorKind, res.Output)
		})
	}
}

func TestRun_OutputTruncated(t *testing.T) {
	res := inProcess(Limits{MaxOutputChars: 100}).Run(context.Background(), "for i in range(1000):\n    print(i)")
	require.True(t, res.OK, res.Output)
	assert.LessOrEqual(t, len(res.Output), 160)
	assert.Contains(t, res.Output, "output truncated")
}

func TestRun_CancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res := inProcess(Limits{MaxSteps: 1 << 62}).Run(ctx, "while True:\n    pass")
	assert.False(t, res.OK)
	assert.Equal(t, KindTimeout, res.ErrorKind)
}

func TestFormatFloat(t *testing.T) {
	tests := []struct {
		in   float64
		want string
	}{
		{0.1 + 0.2, "0.3"},
		{2649.5799999999995, "2649.58"},
		{1234567890123.0, "1234567890123"},
		{123456789012.34, "123456789012.34"},
		{999999999999999.0, "999999999999999"},
		{1e22, "1e+22"},
		{12345678901234567.0, "12345678901234568"},
		{1e15 + 3, "1000000000000003"},
		{1.5e-9, "1.5e-09"},
		{math.Copysign(0, -1), "0"},
		{3, "3"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, formatFloat(tt.in))
	}
}

// TestRun_ReviewRegressions pins the fixes from the PR review.
func TestRun_ReviewRegressions(t *testing.T) {
	tests := []struct {
		name string
		code string
		ok   bool
		want string
	}{
		{"self-referential list prints", "a = []\na.append(a)\nprint(a)", true, "[[...]]"},
		{"self-referential dict", "d = {}\nd['k'] = d\nd", true, "= {\"k\": {...}}"},
		{"string literal ending in f", "d = {'a': 1, 'f': 2}\nprint('temp in F', d['f'])", true, "temp in F 2"},
		{"bare f string", "x = 'f'\nx", true, "= f"},
		{"round big int exact", "round(10000000000000001)", true, "= 10000000000000001"},
		{"round big float", "round(1e19)", true, "= 10000000000000000000"},
		{"round nan rejected", "round(float('nan'))", false, "not a finite number"},
		{"round digits bounded", "round(1.5, 20000000)", false, "ndigits must be"},
		{"round int to hundreds", "round(12350, -2)", true, "= 12400"},
		{"fmt negative zero", "fmt(-0.001)", true, "= 0.00"},
		{"days across centuries", "days('1600-01-01', '2026-01-01')", true, "= 155594"},
		{"hm rejects garbage", "hm('21:15:99zz')", false, "HH:MM"},
		{"hm rejects one-digit minutes", "hm('1.5')", false, "HH:MM"},
		{"hm_str bounded", "hm_str(-9223372036854775807)", false, "out of range"},
		{"pow zero negative", "pow(0, -1)", false, "division by zero"},
		{"pow result bits bounded", "pow(pow(2, 64), 64)", false, "too large"},
		{"print end kwarg", "print(1, end='')\nprint(2)", true, "12"},
		{"print unknown kwarg", "print(1, file=2)", false, "unexpected keyword"},
		{"fail text is not steps", "fail('too many steps')", false, "too many steps"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := run(t, tt.code)
			assert.Equal(t, tt.ok, res.OK, res.Output)
			assert.Contains(t, res.Output, tt.want)
			if tt.name == "fail text is not steps" {
				assert.Equal(t, KindRuntime, res.ErrorKind)
			}
		})
	}
}

func TestSession_FunctionsAreNotKept(t *testing.T) {
	s := inProcess(Limits{})
	ctx := context.Background()
	require.True(t, s.Run(ctx, "def show(v):\n    print('value', v)\nx = 1").OK)
	assert.Equal(t, []string{"x"}, s.Variables())
	res := s.Run(ctx, "show(2)")
	assert.False(t, res.OK)
	assert.Contains(t, res.Output, "undefined: show")
}

func TestSession_OutputCapCoversResultAndErrors(t *testing.T) {
	for _, code := range []string{"'a' * 100000", "fail('x' * 100000)"} {
		res := inProcess(Limits{MaxOutputChars: 500}).Run(context.Background(), code)
		assert.LessOrEqual(t, len([]rune(res.Output)), 500, code)
	}
}

func TestSession_NoRunner(t *testing.T) {
	res := NewSession(nil, Limits{}).Run(context.Background(), "1")
	assert.False(t, res.OK)
	assert.Equal(t, KindUnavailable, res.ErrorKind)
}

func TestRunner(t *testing.T) {
	if testing.Short() {
		t.Skip("spawns worker processes")
	}
	r := newTestRunner(t, 512<<20)
	ctx := context.Background()

	t.Run("self test", func(t *testing.T) {
		require.NoError(t, r.SelfTest(ctx))
	})

	t.Run("variables survive across calls", func(t *testing.T) {
		s := NewSession(r, Limits{})
		first := s.Run(ctx, "total = 10000\nprint('set')")
		require.True(t, first.OK, first.Output)
		assert.Equal(t, "set", first.Output)
		second := s.Run(ctx, "total * 2")
		require.True(t, second.OK, second.Output)
		assert.Equal(t, "= 20000", second.Output, "replayed program output must not repeat")
		assert.Equal(t, []string{"total"}, s.Variables())
	})

	t.Run("uninterruptible builtin is killed", func(t *testing.T) {
		start := time.Now()
		res := NewSession(r, Limits{Timeout: 200 * time.Millisecond}).Run(ctx, "sum(range(10000000000))")
		assert.Equal(t, KindTimeout, res.ErrorKind, res.Output)
		assert.Less(t, time.Since(start), 200*time.Millisecond+startupGrace+time.Second)
	})

	t.Run("single huge allocation ends only the worker", func(t *testing.T) {
		res := NewSession(r, Limits{Timeout: 20 * time.Second}).Run(ctx, "x = [0] * 500000000\nlen(x)")
		assert.Equal(t, KindMemory, res.ErrorKind, res.Output)
	})

	t.Run("huge final value is truncated in the worker", func(t *testing.T) {
		res := NewSession(r, Limits{}).Run(ctx, "'a' * 3000000")
		require.True(t, res.OK, res.Output)
		assert.LessOrEqual(t, utf8.RuneCountInString(res.Output), DefaultLimits().MaxOutputChars)
	})

	t.Run("cycle no longer crashes", func(t *testing.T) {
		res := NewSession(r, Limits{}).Run(ctx, "a = []\na.append(a)\na")
		require.True(t, res.OK, res.Output)
		assert.Equal(t, "= [[...]]", res.Output)
	})

	t.Run("worker gets no secrets", func(t *testing.T) {
		env := workerEnvironment(DefaultLimits())
		for _, kv := range env {
			assert.NotContains(t, kv, "API_KEY")
		}
		assert.Len(t, env, 3)
	})
}

func TestWorkerOutcome(t *testing.T) {
	l := DefaultLimits()
	exitErr := errors.New("exit status 2")
	tests := []struct {
		name   string
		err    error
		stdout string
		stderr string
		kind   string
		want   string
	}{
		{"reply", nil, `{"output":"= 2","ok":true}`, "", "", "= 2"},
		{"go oom", exitErr, "", "fatal error: runtime: out of memory\n", KindMemory, "256 MB"},
		{"race allocator oom", exitErr, "", "==1==ERROR: ThreadSanitizer failed to allocate 0x1 (1) bytes (errno: 12)", KindMemory, "memory"},
		{"stack overflow", exitErr, "", "runtime: goroutine stack exceeds\nfatal error: stack overflow\n", KindCrash, "fatal error: stack overflow"},
		{"silent exit", exitErr, "", "", KindCrash, "worker exited unexpectedly"},
		{"garbage reply", nil, "not json", "", KindCrash, "unreadable"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := workerOutcome(tt.err, []byte(tt.stdout), tt.stderr, l)
			assert.Equal(t, tt.kind, res.ErrorKind)
			assert.Contains(t, res.Output, tt.want)
		})
	}
}

func TestRun_FStringHintKeepsParserError(t *testing.T) {
	for _, code := range []string{
		"d = {'f': 1}\nx = 2 ** 3",
		"sex = 'F'\nimport math",
		"print('f', 1)\ny = 1 +",
	} {
		res := run(t, code)
		assert.False(t, res.OK, code)
		assert.NotContains(t, res.Output, "f-string", code)
		assert.Contains(t, res.Output, "calc:", "parser position kept: "+code)
	}
	res := run(t, "x = 1\nprint(f'{x}')")
	assert.Contains(t, res.Output, "got string literal", "original parser message kept")
	assert.Contains(t, res.Output, "f-strings are not supported")
}

func TestSession_ReplayHasItsOwnBudget(t *testing.T) {
	s := inProcess(Limits{MaxSteps: 100_000})
	ctx := context.Background()
	prog := "t = 0\nfor i in range(8000):\n    t += i\nt"
	for i := 1; i <= 4; i++ {
		res := s.Run(ctx, prog)
		require.True(t, res.OK, "call %d: %s", i, res.Output)
	}
}

// replayFailer reports a replay failure, as a worker does when earlier
// programs no longer run.
type replayFailer struct{}

func (replayFailer) execute(context.Context, request) Result {
	return Result{ErrorKind: KindReplay, Output: "ERROR: could not restore variables"}
}

func TestSession_ReplayFailureClearsHistory(t *testing.T) {
	s := inProcess(Limits{})
	require.True(t, s.Run(context.Background(), "x = 1").OK)
	s.exec = replayFailer{}
	s.Run(context.Background(), "x")
	assert.Empty(t, s.history)
	assert.Empty(t, s.Variables())
}

func TestSession_ForgottenFunctionHint(t *testing.T) {
	s := inProcess(Limits{})
	require.True(t, s.Run(context.Background(), "def share(v):\n    return v / 4").OK)
	res := s.Run(context.Background(), "share(100)")
	assert.Contains(t, res.Output, "define share again")
}

func TestRun_OneTuple(t *testing.T) {
	res := run(t, "(0.1 + 0.2,)")
	assert.Equal(t, "= (0.3,)", res.Output)
}

func TestCapped_CopyIsBounded(t *testing.T) {
	c := &capped{max: 10}
	n, err := io.Copy(c, strings.NewReader(strings.Repeat("a", 1000)))
	require.NoError(t, err)
	assert.Equal(t, int64(1000), n)
	assert.Len(t, c.Bytes(), 10)
	assert.True(t, c.overflow)
}

func TestTruncateRunes(t *testing.T) {
	assert.Equal(t, "short", truncateRunes("short", 100))
	got := truncateRunes(strings.Repeat("я", 200), 50)
	assert.Equal(t, 50, utf8.RuneCountInString(got))
	assert.True(t, utf8.ValidString(got))
	assert.LessOrEqual(t, utf8.RuneCountInString(truncateRunes(strings.Repeat("a", 100), 10)), 40)
}
