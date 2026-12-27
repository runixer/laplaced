package tools

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/projects"
	"github.com/runixer/laplaced/internal/storage"
	"github.com/runixer/laplaced/internal/testutil"
)

func newProjectExecutor(t *testing.T, privacy bool) (*ToolExecutor, *storage.Store, *testutil.MockStorage) {
	t.Helper()
	store, err := storage.NewSQLiteStore(testutil.TestLogger(), ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Init())

	users := new(testutil.MockStorage)
	users.On("GetPrivacyMode", testutil.TestUserID).Return(privacy, nil).Maybe()

	cfg := testutil.TestConfig()
	cfg.Tools = append(cfg.Tools, config.ToolConfig{Name: "manage_project", Model: "memory"})
	e := NewToolExecutor(new(testutil.MockLLMClient), store, store, cfg, testutil.TestLogger())
	e.SetUserRepository(users)
	e.SetProjectService(projects.NewService(store, config.ProjectsConfig{}, testutil.TestLogger()))
	return e, store, users
}

func TestManageProject_CreateThenRejectThenGet(t *testing.T) {
	e, store, users := newProjectExecutor(t, false)
	ctx := context.Background()
	cc := CallContext{UserID: testutil.TestUserID}

	res, err := e.ExecuteToolCall(ctx, cc, "manage_project", `{"action":"create","title":"Kitchen renovation",
		"set":[{"section":"budget","label":"total","value":"600k RUB","source":"user"}]}`)
	require.NoError(t, err)
	assert.Contains(t, res.Content, "Created Project:")

	list, err := store.ListProjects(ctx, testutil.TestUserID)
	require.NoError(t, err)
	require.Len(t, list, 1)
	id := list[0].ID

	// A model-facing rejection comes back as content, not as a tool error.
	res, err = e.ExecuteToolCall(ctx, cc, "manage_project", `{"action":"update","project_id":"Project:`+itoa(id)+`",
		"set":[{"section":"budget","label":"total","value":"450k RUB","source":"source","source_ref":"contractor estimate"}]}`)
	require.NoError(t, err)
	assert.Contains(t, res.Content, "Rejected, NOTHING was saved")
	assert.True(t, res.Rejected)
	assert.Contains(t, res.Content, "user's own value")

	res, err = e.ExecuteToolCall(ctx, cc, "manage_project", `{"action":"get","project_id":`+itoa(id)+`}`)
	require.NoError(t, err)
	assert.Contains(t, res.Content, "- total: 600k RUB [user]")
	assert.False(t, res.Rejected)
	users.AssertExpectations(t)
}

func TestManageProject_PrivacyModeBlocksWrites(t *testing.T) {
	e, store, _ := newProjectExecutor(t, true)
	ctx := context.Background()
	cc := CallContext{UserID: testutil.TestUserID}

	res, err := e.ExecuteToolCall(ctx, cc, "manage_project", `{"action":"create","title":"Secret plan"}`)
	require.NoError(t, err)
	assert.Contains(t, res.Content, "privacy mode is on")
	list, _ := store.ListProjects(ctx, testutil.TestUserID)
	assert.Empty(t, list)

	// Reads are still allowed.
	res, err = e.ExecuteToolCall(ctx, cc, "manage_project", `{"action":"list"}`)
	require.NoError(t, err)
	assert.Contains(t, res.Content, "no projects")
}

func TestManageProject_BadArgumentsAndNotConfigured(t *testing.T) {
	e, _, _ := newProjectExecutor(t, false)
	res, err := e.performManageProject(context.Background(), CallContext{UserID: testutil.TestUserID}, `{"action":"get","project_id":"jumper"}`)
	require.NoError(t, err)
	assert.Contains(t, res.Content, "Invalid manage_project arguments")
	assert.True(t, res.Rejected)

	bare := &ToolExecutor{logger: testutil.TestLogger()}
	_, err = bare.performManageProject(context.Background(), CallContext{UserID: testutil.TestUserID}, `{"action":"list"}`)
	assert.Error(t, err)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestManageProject_PrivacyLookupFailureBlocksWrites(t *testing.T) {
	store, err := storage.NewSQLiteStore(testutil.TestLogger(), ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Init())
	users := new(testutil.MockStorage)
	users.On("GetPrivacyMode", testutil.TestUserID).Return(false, assert.AnError)

	cfg := testutil.TestConfig()
	cfg.Tools = append(cfg.Tools, config.ToolConfig{Name: "manage_project", Model: "memory"})
	e := NewToolExecutor(new(testutil.MockLLMClient), store, store, cfg, testutil.TestLogger())
	e.SetUserRepository(users)
	e.SetProjectService(projects.NewService(store, config.ProjectsConfig{}, testutil.TestLogger()))

	res, err := e.ExecuteToolCall(context.Background(), CallContext{UserID: testutil.TestUserID}, "manage_project", `{"action":"create","title":"Shed"}`)
	require.NoError(t, err)
	assert.Contains(t, res.Content, "Not saved")
	list, _ := store.ListProjects(context.Background(), testutil.TestUserID)
	assert.Empty(t, list)
}
