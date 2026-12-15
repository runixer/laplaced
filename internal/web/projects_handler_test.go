package web

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runixer/laplaced/internal/storage"
	"github.com/runixer/laplaced/internal/testutil"
)

func newProjectsServer(t *testing.T) (*Server, *storage.Store, *testutil.MockStorage) {
	t.Helper()
	server, mockStorage, _ := setupTestServer(t)
	store, err := storage.NewSQLiteStore(testutil.TestLogger(), ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Init())
	server.SetProjectRepository(store)
	mockStorage.On("GetAllUsers").Return([]storage.User{{ID: "123"}, {ID: "456"}}, nil)
	return server, store, mockStorage
}

func TestProjectsHandler_RendersCardsWithProvenance(t *testing.T) {
	server, store, _ := newProjectsServer(t)
	ctx := context.Background()
	prev := "57 cm"
	id, err := store.CreateProject(ctx, storage.Project{UserID: "123", Title: "Yellow jumper", Summary: "back done"},
		[]storage.ProjectEntry{
			{Section: "gauge", Label: "pattern", Value: "18 x 29.5", Source: storage.SourceExternal, SourceRef: "pattern Silence"},
		}, []storage.ProjectEvent{{Op: storage.ProjectOpCreate, Reason: "started"}})
	require.NoError(t, err)
	_, err = store.ApplyProjectChange(ctx, storage.ProjectChange{ProjectID: id, UserID: "123", ExpectedVersion: 1,
		Upserts: []storage.ProjectEntry{{Section: "decisions", Label: "width", Value: prev, Source: storage.SourceAgreed}}})
	require.NoError(t, err)
	_, err = store.ApplyProjectChange(ctx, storage.ProjectChange{ProjectID: id, UserID: "123", ExpectedVersion: 2,
		Upserts: []storage.ProjectEntry{{Section: "decisions", Label: "width", Value: "58 cm", Source: storage.SourceAgreed}}})
	require.NoError(t, err)
	_, err = store.CreateProject(ctx, storage.Project{UserID: "456", Title: "Someone else's renovation"}, nil, nil)
	require.NoError(t, err)

	req := testutil.NewTestRequest(t, "GET", "/ui/debug/projects?user_id=123", nil)
	rr := testutil.ExecuteRequest(t, http.HandlerFunc(server.projectsHandler), req)

	require.Equal(t, http.StatusOK, rr.Code)
	body := rr.Body.String()
	assert.Contains(t, body, "Yellow jumper")
	assert.Contains(t, body, "pattern Silence")
	assert.Contains(t, body, "was: 57 cm")
	assert.Contains(t, body, "started")
	assert.NotContains(t, body, "Someone else", "only the selected user's projects")
}

func TestProjectsHandler_StatusFilterAndErrors(t *testing.T) {
	server, store, _ := newProjectsServer(t)
	_, err := store.CreateProject(context.Background(), storage.Project{UserID: "123", Title: "Paused one", Status: storage.ProjectPaused}, nil, nil)
	require.NoError(t, err)

	rr := testutil.ExecuteRequest(t, http.HandlerFunc(server.projectsHandler),
		testutil.NewTestRequest(t, "GET", "/ui/debug/projects?user_id=123&status=active", nil))
	require.Equal(t, http.StatusOK, rr.Code)
	assert.NotContains(t, rr.Body.String(), "Paused one")

	rr = testutil.ExecuteRequest(t, http.HandlerFunc(server.projectsHandler),
		testutil.NewTestRequest(t, "GET", "/ui/debug/projects?user_id=123&status=bogus", nil))
	require.Equal(t, http.StatusOK, rr.Code)
	assert.Contains(t, rr.Body.String(), "Paused one", "unknown status falls back to all")

	rr = testutil.ExecuteRequest(t, http.HandlerFunc(server.projectsHandler),
		testutil.NewTestRequest(t, "POST", "/ui/debug/projects", nil))
	assert.Equal(t, http.StatusMethodNotAllowed, rr.Code)

	server.projectRepo = nil
	rr = testutil.ExecuteRequest(t, http.HandlerFunc(server.projectsHandler),
		testutil.NewTestRequest(t, "GET", "/ui/debug/projects?user_id=123", nil))
	assert.Equal(t, http.StatusInternalServerError, rr.Code)
}
