package tools

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runixer/laplaced/internal/calc"
	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/testutil"
)

func TestMain(m *testing.M) {
	// The test binary doubles as the calculator worker.
	calc.RunWorkerIfRequested()
	os.Exit(m.Run())
}

// setupCalculateTest builds an executor whose calculator runs workers from
// this test binary.
func setupCalculateTest(t *testing.T) *ToolExecutor {
	t.Helper()
	mockStore := new(testutil.MockStorage)
	exec := NewToolExecutor(new(testutil.MockLLMClient), mockStore, mockStore, testutil.TestConfig(), testutil.TestLogger())
	runner, err := calc.NewRunner(calc.RunnerConfig{MaxParallel: 2})
	require.NoError(t, err)
	exec.SetCalcRunner(runner)
	return exec
}

func TestPerformCalculate(t *testing.T) {
	tests := []struct {
		name    string
		args    map[string]interface{}
		want    string
		wantErr bool
	}{
		{"result", map[string]interface{}{"code": "10000 * 1.15"}, "= 11500", false},
		{"program error is content", map[string]interface{}{"code": "2 ** 3"}, "pow(x, y)", false},
		{"missing code", map[string]interface{}{}, "", true},
		{"blank code", map[string]interface{}{"code": "  "}, "", true},
	}
	exec := setupCalculateTest(t)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := exec.performCalculate(context.Background(), CallContext{UserID: testutil.TestUserID}, tt.args)
			if tt.wantErr {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Contains(t, res.Content, tt.want)
		})
	}
}

func TestPerformCalculate_SessionSpansCalls(t *testing.T) {
	exec := setupCalculateTest(t)
	exec.cfg.Calculator.MaxCallsPerTurn = 2
	cc := CallContext{UserID: testutil.TestUserID, Calc: exec.NewCalcSession()}
	ctx := context.Background()

	res, err := exec.performCalculate(ctx, cc, map[string]interface{}{"code": "bill = 4000 + 6000"})
	require.NoError(t, err)
	assert.NotContains(t, res.Content, "ERROR")

	res, err = exec.performCalculate(ctx, cc, map[string]interface{}{"code": "bill / 4"})
	require.NoError(t, err)
	assert.Equal(t, "= 2500", res.Content)

	res, err = exec.performCalculate(ctx, cc, map[string]interface{}{"code": "1"})
	require.NoError(t, err)
	assert.Contains(t, res.Content, "calculation limit")
}

func TestPerformCalculate_NoRunner(t *testing.T) {
	mockStore := new(testutil.MockStorage)
	exec := NewToolExecutor(new(testutil.MockLLMClient), mockStore, mockStore, testutil.TestConfig(), testutil.TestLogger())
	res, err := exec.performCalculate(context.Background(), CallContext{UserID: testutil.TestUserID}, map[string]interface{}{"code": "1 + 1"})
	require.NoError(t, err)
	assert.Contains(t, res.Content, "not available")
}

func TestStartCalcRunner(t *testing.T) {
	cfg := testutil.TestConfig()
	cfg.Tools = []config.ToolConfig{{Name: "search_history"}}
	assert.Nil(t, StartCalcRunner(context.Background(), cfg, testutil.TestLogger()), "not configured → no runner")

	cfg.Tools = []config.ToolConfig{{Name: "calculate"}}
	r := StartCalcRunner(context.Background(), cfg, testutil.TestLogger())
	require.NotNil(t, r, "self-test must pass with the test binary as worker")
	assert.True(t, cfg.ToolConfigured("calculate"))
}

func TestCalcLimits(t *testing.T) {
	assert.Equal(t, calc.Limits{}, CalcLimits(nil))

	cfg := testutil.TestConfig()
	cfg.Calculator.MaxCallsPerTurn = 7
	cfg.Calculator.Timeout = "500ms"
	cfg.Calculator.MaxMemoryMB = 64
	l := CalcLimits(cfg)
	assert.Equal(t, 7, l.MaxCalls)
	assert.Equal(t, 500*time.Millisecond, l.Timeout)
	assert.Equal(t, uint64(64<<20), l.MaxHeapGrowth, "64 MB is raised to the 128 MB minimum, halved")
}

func TestErrorLine(t *testing.T) {
	assert.Equal(t, "Error: division by zero", errorLine("ERROR: Traceback (most recent call last):\n  calc:1:3: in <toplevel>\nError: division by zero"))
	assert.Equal(t, "ERROR: calc:1:3: got '**'", errorLine("ERROR: calc:1:3: got '**'\nHINT: use pow"))
}
