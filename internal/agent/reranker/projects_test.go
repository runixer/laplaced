package reranker

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/runixer/laplaced/internal/agent"
	"github.com/runixer/laplaced/internal/llm"
	"github.com/runixer/laplaced/internal/storage"
	"github.com/runixer/laplaced/internal/testutil"
)

func projectCandidate(id int64, title string, session bool) ProjectCandidate {
	return ProjectCandidate{
		ProjectID: id,
		IsSession: session,
		Project: storage.Project{
			ID: id, Title: title, Status: storage.ProjectActive,
			Summary: title + " summary", NextStep: "next for " + title,
			UpdatedAt: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC),
		},
	}
}

func TestExecute_ProjectsSelectedAndFiltered(t *testing.T) {
	mockClient := &testutil.MockLLMClient{}
	cfg := testConfig()
	cfg.Projects.MaxCardsInContext = 2
	r := New(mockClient, cfg, testutil.TestLogger(), testutil.TestTranslator(t), &testutil.MockStorage{}, nil)

	var captured llm.ChatCompletionRequest
	mockClient.On("CreateChatCompletion", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { captured = args.Get(1).(llm.ChatCompletionRequest) }).
		// 99 was never offered, 2 is repeated, 3 exceeds the cap after dedupe.
		Return(makeFinalJSONResponse(`{"project_ids": [{"id":"Project:2","reason":"jumper"}, "99", 2, 1, 3]}`), nil).Once()

	req := &agent.Request{
		Params: map[string]any{
			ParamCandidates: []Candidate{},
			ParamProjectCandidates: []ProjectCandidate{
				projectCandidate(1, "Cardigan", false),
				projectCandidate(2, "Yellow jumper", true),
				projectCandidate(3, "Kitchen", false),
			},
			ParamContextualizedQuery: "rows to armhole",
			ParamOriginalQuery:       "how many rows to the armhole?",
			ParamCurrentMessages:     "how many rows to the armhole?",
		},
		Shared: &agent.SharedContext{UserID: "123"},
	}
	resp, err := r.Execute(context.Background(), req)
	require.NoError(t, err)
	result := resp.Structured.(*Result)
	assert.Equal(t, []int64{2, 1}, result.ProjectIDs())

	var prompt strings.Builder
	for _, m := range captured.Messages {
		if s, ok := m.Content.(string); ok {
			prompt.WriteString(s)
		}
	}
	text := prompt.String()
	assert.Contains(t, text, "[Project:2] Yellow jumper")
	assert.Contains(t, text, "SESSION")
	assert.Contains(t, text, "next for Kitchen")
}

func TestExecute_NoProjectsKeepsPromptFreeOfProjectSection(t *testing.T) {
	mockClient := &testutil.MockLLMClient{}
	r := New(mockClient, testConfig(), testutil.TestLogger(), testutil.TestTranslator(t), &testutil.MockStorage{}, nil)

	var captured llm.ChatCompletionRequest
	mockClient.On("CreateChatCompletion", mock.Anything, mock.Anything).
		Run(func(args mock.Arguments) { captured = args.Get(1).(llm.ChatCompletionRequest) }).
		Return(makeFinalJSONResponse(`{"artifact_ids": [1]}`), nil).Once()

	_, err := r.Execute(context.Background(), &agent.Request{
		Params: map[string]any{
			ParamCandidates:          []Candidate{},
			ParamArtifactCandidates:  []ArtifactCandidate{mockArtifactCandidate(1, "pdf", "a.pdf")},
			ParamContextualizedQuery: "q",
			ParamOriginalQuery:       "q",
			ParamCurrentMessages:     "q",
		},
		Shared: &agent.SharedContext{UserID: "123"},
	})
	require.NoError(t, err)
	for _, m := range captured.Messages {
		if s, ok := m.Content.(string); ok {
			assert.NotContains(t, s, "project_candidates")
			assert.NotContains(t, s, "<projects>")
		}
	}
}

func TestParseProjectID(t *testing.T) {
	for in, want := range map[string]int64{"7": 7, "Project:7": 7} {
		got, err := parseProjectID(in)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	_, err := parseProjectID("Topic:7")
	assert.Error(t, err)
}
