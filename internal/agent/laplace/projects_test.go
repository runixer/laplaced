package laplace

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/runixer/laplaced/internal/agent"
	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/llm"
	"github.com/runixer/laplaced/internal/projects"
	"github.com/runixer/laplaced/internal/rag"
	"github.com/runixer/laplaced/internal/storage"
	"github.com/runixer/laplaced/internal/testutil"
)

type projectsFixture struct {
	lap      *Laplace
	cfg      *config.Config
	msgs     *testutil.MockStorage
	rag      *mockRetriever
	store    *storage.Store
	jumperID int64
	kitchen  int64
}

// newProjectsFixture builds a Laplace with a real SQLite project store and
// two open projects: a knitting project and a renovation.
func newProjectsFixture(t *testing.T, ragEnabled bool) *projectsFixture {
	t.Helper()
	cfg := testutil.TestConfig()
	cfg.RAG.Enabled = ragEnabled
	cfg.Projects.Enabled = true
	cfg.Tools = append(cfg.Tools, config.ToolConfig{Name: "manage_project", Model: "memory"})

	store, err := storage.NewSQLiteStore(testutil.TestLogger(), ":memory:")
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	require.NoError(t, store.Init())

	svc := projects.NewService(store, cfg.Projects, testutil.TestLogger())
	ctx := context.Background()
	res, err := svc.Apply(ctx, testutil.TestUserID, storage.ProjectActorModel, projects.Operation{
		Action: projects.ActionCreate, Title: testutil.Ptr("Yellow jumper"),
		Set: []projects.EntryInput{{Section: "gauge", Label: "mine", Value: "20 sts x 30 rows", Source: "user"}},
	})
	require.NoError(t, err)
	jumper := res.ProjectID
	res, err = svc.Apply(ctx, testutil.TestUserID, storage.ProjectActorModel, projects.Operation{
		Action: projects.ActionCreate, Title: testutil.Ptr("Kitchen renovation"),
		Set: []projects.EntryInput{{Section: "budget", Label: "total", Value: "600k", Source: "user"}},
	})
	require.NoError(t, err)

	msgs := new(testutil.MockStorage)
	ret := new(mockRetriever)
	ret.On("GetRecentTopics", mock.Anything, mock.Anything).Return([]storage.TopicExtended{}, nil)
	lap := New(cfg, new(testutil.MockLLMClient), ret, msgs, msgs, nil, testutil.TestTranslator(t), testutil.TestLogger())
	lap.SetProjectService(svc)
	return &projectsFixture{lap: lap, cfg: cfg, msgs: msgs, rag: ret, store: store, jumperID: jumper, kitchen: res.ProjectID}
}

func sharedCtx() context.Context {
	return agent.WithContext(context.Background(), &agent.SharedContext{UserID: testutil.TestUserID, Language: "en", LoadedAt: time.Now()})
}

func TestLoadContextData_ProjectsOfferedAndSelectedCardInjected(t *testing.T) {
	f := newProjectsFixture(t, true)
	// The session started after both projects were last used: nothing is sticky.
	f.msgs.On("GetUnprocessedMessages", testutil.TestUserID).Return([]storage.Message{
		{ID: 1, Role: "user", Content: "how many rows to the armhole?", CreatedAt: time.Now().Add(time.Hour)},
	}, nil)

	var opts *rag.RetrievalOptions
	f.rag.On("Retrieve", mock.Anything, testutil.TestUserID, mock.Anything, mock.AnythingOfType("*rag.RetrievalOptions")).
		Run(func(args mock.Arguments) { opts = args.Get(3).(*rag.RetrievalOptions) }).
		Return(&rag.RetrievalResult{ProjectIDs: []int64{f.jumperID}}, &rag.RetrievalDebugInfo{}, nil)

	data, err := f.lap.LoadContextData(sharedCtx(), testutil.TestUserID, "how many rows to the armhole?", nil)
	require.NoError(t, err)

	require.NotNil(t, opts)
	assert.Len(t, opts.ProjectCandidates, 2, "both open projects are offered to the reranker")
	for _, c := range opts.ProjectCandidates {
		assert.False(t, c.IsSession)
	}
	assert.Equal(t, []int64{f.jumperID}, data.ProjectCardIDs)
	assert.Contains(t, data.ProjectsContext, "<user_projects>")
	assert.Contains(t, data.ProjectsContext, "- mine: 20 sts x 30 rows [user]")
	assert.Contains(t, data.ProjectsContext, "Kitchen renovation", "the index lists every open project")
	assert.NotContains(t, data.ProjectsContext, "600k", "unselected cards stay out")

	// The card leads the memory-context message.
	msgs := f.lap.BuildMessages(context.Background(), data, "how many rows?", nil, "")
	var memory string
	for _, m := range msgs {
		if parts, ok := m.Content.([]interface{}); ok && m.Role == "user" {
			if tp, ok := parts[0].(llm.TextPart); ok && memory == "" {
				memory = tp.Text
			}
		}
	}
	assert.Contains(t, memory, "<user_projects>")
	assert.Positive(t, data.TokenEstimates.MemoryContext)

	// Injection marks the card used, so the next turn of this session keeps it.
	p, err := f.store.GetProject(context.Background(), testutil.TestUserID, f.jumperID)
	require.NoError(t, err)
	require.NotNil(t, p.LastUsedAt)
}

func TestLoadContextData_ProjectsStickyWithoutRAG(t *testing.T) {
	f := newProjectsFixture(t, false)
	// Both projects were used (created) after the session began, so both carry over.
	f.msgs.On("GetUnprocessedMessages", testutil.TestUserID).Return([]storage.Message{
		{ID: 1, Role: "user", Content: "hi", CreatedAt: time.Now().Add(-time.Hour)},
	}, nil)

	data, err := f.lap.LoadContextData(sharedCtx(), testutil.TestUserID, "hi", nil)
	require.NoError(t, err)
	assert.Len(t, data.ProjectCardIDs, 2)
	assert.Contains(t, data.ProjectsContext, "600k")
	f.rag.AssertNotCalled(t, "Retrieve", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
}

func TestLoadContextData_ProjectsDisabled(t *testing.T) {
	f := newProjectsFixture(t, false)
	f.cfg.Projects.Enabled = false
	f.msgs.On("GetUnprocessedMessages", testutil.TestUserID).Return([]storage.Message{
		{ID: 1, Role: "user", Content: "hi", CreatedAt: time.Now().Add(-time.Hour)},
	}, nil)

	data, err := f.lap.LoadContextData(sharedCtx(), testutil.TestUserID, "hi", nil)
	require.NoError(t, err)
	assert.Empty(t, data.ProjectsContext)
}
