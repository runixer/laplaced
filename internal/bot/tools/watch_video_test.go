package tools

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/runixer/laplaced/internal/agentlog"
	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/fetch"
	"github.com/runixer/laplaced/internal/files"
	"github.com/runixer/laplaced/internal/i18n"
	"github.com/runixer/laplaced/internal/llm"
	"github.com/runixer/laplaced/internal/storage"
	"github.com/runixer/laplaced/internal/testutil"
)

const (
	watchTestURL       = "https://youtu.be/AbCdEfGhIjK?is=shareToken123"
	watchTestCanonical = "https://www.youtube.com/watch?v=AbCdEfGhIjK"
	watchTestChatModel = "google/test-chat-model"
)

// watchEnv is an executor over a real SQLite store and disk file storage:
// the cache path (save → look up → read back) is the behavior under test, so
// only the LLM is mocked.
type watchEnv struct {
	exec  *ToolExecutor
	llm   *testutil.MockLLMClient
	store *storage.Store
	files files.Storage
}

func newWatchEnv(t *testing.T) *watchEnv {
	t.Helper()
	dir := t.TempDir()
	store, err := storage.NewSQLiteStore(testutil.TestLogger(), filepath.Join(dir, "test.db"))
	require.NoError(t, err)
	require.NoError(t, store.Init())
	t.Cleanup(func() { _ = store.Close() })

	cfg := testutil.TestConfig()
	cfg.Tools = []config.ToolConfig{{Name: "watch_video"}, {Name: "read_url"}}

	tr, err := i18n.NewTranslator("en")
	require.NoError(t, err)

	mockLLM := new(testutil.MockLLMClient)
	fs := files.NewFileStorage(filepath.Join(dir, "artifacts"), testutil.TestLogger())
	exec := NewToolExecutor(mockLLM, store, store, cfg, testutil.TestLogger())
	exec.SetArtifactRepository(store)
	exec.SetFileStorage(fs)
	exec.SetMessageRepository(store)
	exec.SetUserRepository(store)
	exec.SetTranslator(tr)
	exec.SetAgentLogger(agentlog.NewLogger(store, testutil.TestLogger(), true))
	return &watchEnv{exec: exec, llm: mockLLM, store: store, files: fs}
}

func (env *watchEnv) cc(userID storage.ScopeID) CallContext {
	return CallContext{UserID: userID, ChatModel: watchTestChatModel}
}

// expectWatch registers one model call for the canonical URL whose prompt
// satisfies promptCheck, returning notes.
func (env *watchEnv) expectWatch(model, notes string, promptCheck func(string) bool) *mock.Call {
	return env.llm.On("CreateChatCompletion", mock.Anything, mock.MatchedBy(func(req llm.ChatCompletionRequest) bool {
		if req.Model != model || len(req.Messages) != 1 {
			return false
		}
		parts, ok := req.Messages[0].Content.([]interface{})
		if !ok || len(parts) != 2 {
			return false
		}
		text, ok1 := parts[0].(llm.TextPart)
		video, ok2 := parts[1].(llm.VideoURLPart)
		return ok1 && ok2 && video.Type == "video_url" && video.VideoURL.URL == watchTestCanonical &&
			(promptCheck == nil || promptCheck(text.Text))
	})).Return(llm.ChatCompletionResponse{
		Provider: "Google",
		Choices:  []llm.ResponseChoice{{Message: llm.ResponseMessage{Role: "assistant", Content: notes}}},
		Usage:    llm.Usage{PromptTokens: 12000, CompletionTokens: 900},
	}, nil)
}

func (env *watchEnv) notesArtifacts(t *testing.T, userID storage.ScopeID) []storage.Artifact {
	t.Helper()
	got, _, err := env.store.GetArtifacts(storage.ArtifactFilter{UserID: userID, OriginalNamePrefix: "youtube_AbCdEfGhIjK"}, 50, 0)
	require.NoError(t, err)
	return got
}

func (env *watchEnv) call(t *testing.T, userID storage.ScopeID, args string) *Result {
	t.Helper()
	res, err := env.exec.ExecuteToolCall(context.Background(), env.cc(userID), "watch_video", args)
	require.NoError(t, err)
	return res
}

func TestWatchVideo_WatchesSavesAndReusesNotes(t *testing.T) {
	env := newWatchEnv(t)
	user := storage.ScopeID("100")
	require.NoError(t, env.store.AddMessageToHistory(user, storage.Message{Role: "user", Content: "what is in this video? " + watchTestURL}))
	recent, err := env.store.GetRecentHistory(user, 1)
	require.NoError(t, err)
	userMsgID := recent[0].ID

	env.expectWatch(watchTestChatModel, "Notes: tie a knot on the lurex thread [00:30]. Cast on 100 stitches.",
		func(p string) bool { return strings.Contains(p, "which thread gets a knot?") }).Once()

	// First call watches.
	res := env.call(t, user, `{"url":"`+watchTestURL+`","question":"which thread gets a knot?"}`)
	assert.Contains(t, res.Content, "Cast on 100 stitches.")
	assert.Contains(t, res.Content, "**Video:** "+watchTestCanonical)
	assert.NotContains(t, res.Content, "SAVED notes")
	require.Len(t, res.Citations, 2, "the URL as sent and the canonical form are both citable")
	assert.Equal(t, watchTestURL, res.Citations[0].URL)
	assert.Equal(t, watchTestCanonical, res.Citations[1].URL)
	assert.Empty(t, res.GeneratedArtifacts, "notes are never delivered to the chat")
	assert.Empty(t, res.GeneratedArtifactIDs)

	saved := env.notesArtifacts(t, user)
	require.Len(t, saved, 1)
	a := saved[0]
	assert.Equal(t, "youtube_AbCdEfGhIjK.md", a.OriginalName)
	assert.Equal(t, "document", a.FileType)
	assert.Equal(t, "text/markdown", a.MimeType)
	assert.Equal(t, "pending", a.State, "the extractor indexes it like any document")
	assert.Equal(t, userMsgID, a.MessageID, "linked to the asking message for session injection")
	require.NotNil(t, a.UserContext)
	assert.Contains(t, *a.UserContext, "which thread gets a knot?")
	body, err := env.files.ReadFile(context.Background(), a.FilePath)
	require.NoError(t, err)
	assert.Contains(t, string(body), "Source: "+watchTestCanonical)
	assert.Contains(t, string(body), "Cast on 100 stitches.")

	// Second call (any link form) comes from storage without a model call.
	res = env.call(t, user, `{"url":"https://www.youtube.com/watch?v=AbCdEfGhIjK","question":"how many stitches?"}`)
	assert.Contains(t, res.Content, "SAVED notes")
	assert.Contains(t, res.Content, "rewatch=true")
	assert.Contains(t, res.Content, "Cast on 100 stitches.")

	env.llm.AssertExpectations(t)
	env.llm.AssertNumberOfCalls(t, "CreateChatCompletion", 1)
}

func TestWatchVideo_RewatchIgnoresSavedNotesAndAppends(t *testing.T) {
	env := newWatchEnv(t)
	user := storage.ScopeID("100")

	env.expectWatch(watchTestChatModel, "Full notes part.", nil).Once()
	env.call(t, user, `{"url":"`+watchTestURL+`"}`)

	env.expectWatch(watchTestChatModel, "At [01:10] she holds the thread under the index finger.", func(p string) bool {
		return strings.Contains(p, "already has notes") && strings.Contains(p, "how does she hold the thread?")
	}).Once()
	res := env.call(t, user, `{"url":"`+watchTestURL+`","question":"how does she hold the thread?","rewatch":true}`)
	assert.Contains(t, res.Content, "under the index finger")
	assert.NotContains(t, res.Content, "SAVED notes")

	saved := env.notesArtifacts(t, user)
	require.Len(t, saved, 2)
	assert.Regexp(t, `^youtube_AbCdEfGhIjK_\d{8}T\d{6}Z\.md$`, saved[0].OriginalName, "newest first: the rewatch part")

	// A cache hit now returns both parts, oldest first.
	res = env.call(t, user, `{"url":"`+watchTestURL+`"}`)
	full := strings.Index(res.Content, "Full notes part.")
	focused := strings.Index(res.Content, "under the index finger")
	require.True(t, full >= 0 && focused >= 0, res.Content)
	assert.Less(t, full, focused)

	env.llm.AssertNumberOfCalls(t, "CreateChatCompletion", 2)
}

func TestWatchVideo_ModelSelection(t *testing.T) {
	t.Run("chat model by default", func(t *testing.T) {
		env := newWatchEnv(t)
		env.expectWatch(watchTestChatModel, "notes", nil).Once()
		env.call(t, "100", `{"url":"`+watchTestURL+`"}`)
		env.llm.AssertExpectations(t)
	})
	t.Run("configured watcher model wins", func(t *testing.T) {
		env := newWatchEnv(t)
		env.exec.cfg.Agents.VideoWatcher.Model = "google/watcher-model"
		env.expectWatch("google/watcher-model", "notes", nil).Once()
		env.call(t, "100", `{"url":"`+watchTestURL+`"}`)
		env.llm.AssertExpectations(t)
	})
	t.Run("global chat model when the turn carries none", func(t *testing.T) {
		env := newWatchEnv(t)
		env.expectWatch(env.exec.cfg.Agents.GetChatModel(), "notes", nil).Once()
		_, err := env.exec.ExecuteToolCall(context.Background(), CallContext{UserID: "100"}, "watch_video", `{"url":"`+watchTestURL+`"}`)
		require.NoError(t, err)
		env.llm.AssertExpectations(t)
	})
}

func TestWatchVideo_UserIsolation(t *testing.T) {
	env := newWatchEnv(t)
	env.expectWatch(watchTestChatModel, "user one's notes", nil).Once()
	env.call(t, "100", `{"url":"`+watchTestURL+`"}`)

	// Another user asking about the same video must not get user 100's notes.
	env.expectWatch(watchTestChatModel, "user two's notes", nil).Once()
	res := env.call(t, "200", `{"url":"`+watchTestURL+`"}`)
	assert.Contains(t, res.Content, "user two's notes")
	assert.NotContains(t, res.Content, "user one's notes")
	assert.Len(t, env.notesArtifacts(t, "100"), 1)
	assert.Len(t, env.notesArtifacts(t, "200"), 1)
	env.llm.AssertNumberOfCalls(t, "CreateChatCompletion", 2)
}

func TestWatchVideo_PrivacyModeSkipsSaving(t *testing.T) {
	env := newWatchEnv(t)
	user := storage.ScopeID("100")
	require.NoError(t, env.store.SetPrivacyMode(user, true))

	env.expectWatch(watchTestChatModel, "private notes", nil).Once()
	res := env.call(t, user, `{"url":"`+watchTestURL+`"}`)
	assert.Contains(t, res.Content, "private notes")
	assert.Empty(t, env.notesArtifacts(t, user))
}

func TestWatchVideo_DoesNotLinkToAssistantMessage(t *testing.T) {
	env := newWatchEnv(t)
	user := storage.ScopeID("100")
	require.NoError(t, env.store.AddMessageToHistory(user, storage.Message{Role: "assistant", Content: "earlier reply"}))

	env.expectWatch(watchTestChatModel, "notes", nil).Once()
	env.call(t, user, `{"url":"`+watchTestURL+`"}`)
	saved := env.notesArtifacts(t, user)
	require.Len(t, saved, 1)
	assert.Zero(t, saved[0].MessageID)
}

func TestWatchVideo_StartOffsetBecomesPromptHint(t *testing.T) {
	env := newWatchEnv(t)
	env.expectWatch(watchTestChatModel, "notes", func(p string) bool { return strings.Contains(p, "points at 01:30") }).Once()
	env.call(t, "100", `{"url":"https://youtu.be/AbCdEfGhIjK?t=90"}`)
	env.llm.AssertExpectations(t)
}

func TestWatchVideo_NotYouTube(t *testing.T) {
	env := newWatchEnv(t)
	res := env.call(t, "100", `{"url":"https://vimeo.com/123456789"}`)
	assert.Contains(t, res.Content, "WATCH FAILED")
	assert.Contains(t, res.Content, "read_url")
	env.llm.AssertNotCalled(t, "CreateChatCompletion", mock.Anything, mock.Anything)
}

func TestWatchVideo_MissingURLIsAnError(t *testing.T) {
	env := newWatchEnv(t)
	_, err := env.exec.ExecuteToolCall(context.Background(), env.cc("100"), "watch_video", `{"question":"x"}`)
	require.Error(t, err)
}

func TestWatchVideo_Failures(t *testing.T) {
	tests := []struct {
		name        string
		err         error
		mustContain string
	}{
		{"unlisted on AI Studio", errors.New(`llm API error: 502: {"error":{"message":"Provider returned error","metadata":{"raw":"{\"error\":{\"code\":403,\"message\":\"The caller does not have permission\",\"status\":\"PERMISSION_DENIED\"}}"}}}`), "cannot be opened"},
		{"too long", errors.New("provider body error: input token count exceeds the maximum context length (code 400)"), "too long to watch"},
		{"timeout", context.DeadlineExceeded, "took too long"},
		{"other upstream", errors.New("llm API error: 503: overloaded"), "retry ONCE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := newWatchEnv(t)
			env.llm.On("CreateChatCompletion", mock.Anything, mock.Anything).Return(nil, tt.err).Once()
			res := env.call(t, "100", `{"url":"`+watchTestURL+`"}`)
			assert.Contains(t, res.Content, "WATCH FAILED")
			assert.Contains(t, res.Content, tt.mustContain)
			assert.Empty(t, env.notesArtifacts(t, "100"), "nothing is saved on failure")
		})
	}
}

func TestWatchVideo_EmptyNotesAreNotSaved(t *testing.T) {
	env := newWatchEnv(t)
	env.expectWatch(watchTestChatModel, "   ", nil).Once()
	res := env.call(t, "100", `{"url":"`+watchTestURL+`"}`)
	assert.Contains(t, res.Content, "returned no notes")
	assert.Empty(t, env.notesArtifacts(t, "100"))
}

func TestClassifyWatchError(t *testing.T) {
	tests := []struct {
		err  error
		want watchErrorKind
	}{
		{errors.New(`"status": "PERMISSION_DENIED"`), watchErrUnavailable},
		{errors.New("The caller does not have permission"), watchErrUnavailable},
		{errors.New("This video is unavailable"), watchErrUnavailable},
		{context.DeadlineExceeded, watchErrTimeout},
		{errors.New("context length exceeded"), watchErrTooLong},
		{errors.New("too many tokens in request"), watchErrTooLong},
		{errors.New("llm API error: 500: internal"), watchErrUpstream},
	}
	for _, tt := range tests {
		t.Run(tt.err.Error(), func(t *testing.T) {
			assert.Equal(t, tt.want, classifyWatchError(tt.err))
		})
	}
}

func TestWatchPrompt_Localized(t *testing.T) {
	for _, lang := range []string{"en", "ru"} {
		t.Run(lang, func(t *testing.T) {
			env := newWatchEnv(t)
			env.exec.cfg.Bot.Language = lang

			full := env.exec.watchPrompt("Q?", 0, false)
			assert.Contains(t, full, "Q?")
			assert.Contains(t, full, "[")
			assert.NotContains(t, full, "{{", "template must render")

			focused := env.exec.watchPrompt("Q?", 75, true)
			assert.Contains(t, focused, "Q?")
			assert.Contains(t, focused, "01:15")
			assert.NotEqual(t, full, focused)
		})
	}
}

func TestReadURL_YouTubeRedirectsToWatchVideo(t *testing.T) {
	t.Run("watch_video configured", func(t *testing.T) {
		env := newWatchEnv(t)
		f := &countingFetcher{}
		env.exec.SetFetcher(f)
		res, err := env.exec.performReadURL(context.Background(), env.cc("100"), map[string]interface{}{"url": watchTestURL})
		require.NoError(t, err)
		assert.Contains(t, res.Content, "watch_video")
		assert.Zero(t, f.calls, "no fetch credit spent on a YouTube page")
	})
	t.Run("watch_video not configured", func(t *testing.T) {
		env := newWatchEnv(t)
		env.exec.cfg.Tools = []config.ToolConfig{{Name: "read_url"}}
		f := &countingFetcher{}
		env.exec.SetFetcher(f)
		_, err := env.exec.performReadURL(context.Background(), env.cc("100"), map[string]interface{}{"url": watchTestURL})
		require.NoError(t, err)
		assert.Equal(t, 1, f.calls)
	})
}

// countingFetcher - local mock; counts fetches for the YouTube redirect test.
type countingFetcher struct{ calls int }

func (f *countingFetcher) Fetch(_ context.Context, rawURL string) (*fetch.Result, error) {
	f.calls++
	return &fetch.Result{Content: "page", FinalURL: rawURL}, nil
}
