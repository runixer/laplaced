package tools

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/runixer/laplaced/internal/agentlog"
	"github.com/runixer/laplaced/internal/llm"
	"github.com/runixer/laplaced/internal/storage"
)

// watchNotesPrefix starts the original_name of every saved notes artifact:
// youtube_<id>.md for full notes, youtube_<id>_<ts>.md for focused rewatches.
const watchNotesPrefix = "youtube_"

// maxSavedNotesParts caps how many saved notes artifacts of one video are
// returned on a cache hit. Rewatches add one each; the newest win.
const maxSavedNotesParts = 10

// watchErrorKind classifies a failed watch for the span and the model.
type watchErrorKind string

const (
	watchErrNotYouTube   watchErrorKind = "not_youtube"
	watchErrUnavailable  watchErrorKind = "unavailable"
	watchErrTooLong      watchErrorKind = "too_long"
	watchErrTimeout      watchErrorKind = "timeout"
	watchErrUpstream     watchErrorKind = "upstream"
	watchErrEmpty        watchErrorKind = "empty"
	watchErrNotAvailable watchErrorKind = "not_configured"
)

// performWatchVideo executes the watch_video tool: the YouTube link goes to a
// Gemini model as a video_url part and the notes it writes come back to the
// chat model. Notes are saved as a markdown artifact, so a later call for the
// same video returns them without watching again unless rewatch is set.
//
// Like read_url, failures come back as non-error *Result content with an
// explicit instruction: a Go error reads to the model as "try something else"
// and starts a search spiral. Go errors remain for programmer faults only.
func (e *ToolExecutor) performWatchVideo(ctx context.Context, cc CallContext, args map[string]interface{}) (*Result, error) {
	rawURL, _ := args["url"].(string)
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil, fmt.Errorf("watch_video: url argument is required")
	}
	question, _ := args["question"].(string)
	question = strings.TrimSpace(question)
	rewatch, _ := args["rewatch"].(bool)

	span := trace.SpanFromContext(ctx)
	span.SetAttributes(attribute.Bool("video_watch.rewatch", rewatch))

	video, ok := parseYouTubeURL(rawURL)
	if !ok {
		span.SetAttributes(attribute.String("video_watch.error_kind", string(watchErrNotYouTube)))
		return &Result{Content: fmt.Sprintf("WATCH FAILED: %s is not a link to a single YouTube video. watch_video only supports YouTube. "+
			"For a web page use read_url; for anything else tell the user honestly you cannot watch it.", rawURL)}, nil
	}
	canonical := video.CanonicalURL()
	span.SetAttributes(attribute.String("video_watch.video_id", video.ID))
	citations := []llm.Citation{{URL: rawURL}}
	if canonical != rawURL {
		citations = append(citations, llm.Citation{URL: canonical})
	}

	if !rewatch {
		if saved := e.loadSavedNotes(ctx, cc.UserID, video.ID); saved != "" {
			span.SetAttributes(attribute.Bool("video_watch.cache_hit", true))
			e.logWatch(ctx, cc, canonical, question, "", saved, nil, 0, map[string]any{
				"video_id": video.ID, "cache_hit": true,
			}, nil)
			return &Result{Content: formatSavedNotes(canonical, saved), Citations: citations}, nil
		}
	}
	span.SetAttributes(attribute.Bool("video_watch.cache_hit", false))

	model := e.cfg.Agents.VideoWatcher.ModelFor(cc.ChatModel)
	if model == "" {
		model = e.cfg.Agents.GetChatModel()
	}
	if model == "" {
		span.SetAttributes(attribute.String("video_watch.error_kind", string(watchErrNotAvailable)))
		return &Result{Content: "WATCH FAILED: video watching is not configured on this bot. Do NOT retry — tell the user you cannot watch videos right now.", Citations: citations}, nil
	}
	span.SetAttributes(attribute.String("video_watch.model", model))

	prompt := e.watchPrompt(question, video.StartSeconds, rewatch && question != "")
	req := llm.ChatCompletionRequest{
		Model: model,
		Messages: []llm.Message{{
			Role: "user",
			Content: []interface{}{
				llm.TextPart{Type: "text", Text: prompt},
				llm.VideoURLPart{Type: "video_url", VideoURL: llm.ImageURLValue{URL: canonical}},
			},
		}},
		UserID: string(cc.UserID),
	}

	callCtx, cancel := context.WithTimeout(ctx, e.cfg.Agents.VideoWatcher.GetTimeout())
	defer cancel()
	start := time.Now()
	resp, err := e.orClient.CreateChatCompletion(callCtx, req)
	duration := time.Since(start)

	if err != nil {
		kind := classifyWatchError(err)
		span.SetAttributes(attribute.String("video_watch.error_kind", string(kind)))
		e.logger.Warn("watch_video failed", "user_id", cc.UserID, "video_id", video.ID, "kind", kind, "error", err)
		content := watchFailureContent(canonical, kind)
		e.logWatch(ctx, cc, canonical, question, model, content, nil, duration, map[string]any{
			"video_id": video.ID, "error_kind": string(kind),
		}, err)
		return &Result{Content: content, Citations: citations}, nil
	}

	notes := ""
	if len(resp.Choices) > 0 {
		notes = strings.TrimSpace(resp.Choices[0].Message.Content)
	}
	span.SetAttributes(
		attribute.String("video_watch.provider", resp.Provider),
		attribute.Int("video_watch.prompt_tokens", resp.Usage.PromptTokens),
	)
	if resp.Usage.Cost != nil {
		span.SetAttributes(attribute.Float64("video_watch.cost_usd", *resp.Usage.Cost))
	}
	if notes == "" {
		span.SetAttributes(attribute.String("video_watch.error_kind", string(watchErrEmpty)))
		content := watchFailureContent(canonical, watchErrEmpty)
		e.logWatch(ctx, cc, canonical, question, model, content, &resp, duration, map[string]any{
			"video_id": video.ID, "error_kind": string(watchErrEmpty), "provider": resp.Provider,
		}, nil)
		return &Result{Content: content, Citations: citations}, nil
	}

	artifactID := e.saveNotes(ctx, cc.UserID, video, question, rewatch, notes)
	if artifactID > 0 {
		span.SetAttributes(attribute.Int64("video_watch.artifact_id", artifactID))
	}
	e.logWatch(ctx, cc, canonical, question, model, notes, &resp, duration, map[string]any{
		"video_id": video.ID, "cache_hit": false, "rewatch": rewatch,
		"provider": resp.Provider, "artifact_id": artifactID,
	}, nil)

	return &Result{Content: formatFreshNotes(canonical, notes), Citations: citations}, nil
}

// watchPrompt renders the localized watch prompt. focused means a rewatch
// aimed at one question: the model answers it instead of rewriting the notes.
func (e *ToolExecutor) watchPrompt(question string, startSeconds int, focused bool) string {
	startHint := ""
	if startSeconds > 0 {
		startHint = formatOffset(startSeconds)
	}
	data := struct {
		Question  string
		StartHint string
		Focused   bool
	}{question, startHint, focused}

	if e.translator != nil {
		if p, err := e.translator.GetTemplate(e.cfg.Bot.Language, "video_watcher.prompt", data); err == nil && p != "" {
			return p
		}
	}
	// Fallback when no translator is wired (tests, embedders).
	var b strings.Builder
	b.WriteString("Watch this YouTube video and write detailed notes: what it is about, materials and parameters verbatim, " +
		"a step-by-step plan with [mm:ss] timestamps and every number verbatim, the author's tips. Write \"not stated\" instead of guessing.")
	if question != "" {
		fmt.Fprintf(&b, "\nAnswer explicitly: %s", question)
	}
	if startHint != "" {
		fmt.Fprintf(&b, "\nThe user's link points at %s.", startHint)
	}
	return b.String()
}

// loadSavedNotes returns the saved notes of one video for this user, oldest
// part first, or "" when there are none. A read failure counts as a miss:
// watching again costs money but never shows the user an error.
func (e *ToolExecutor) loadSavedNotes(ctx context.Context, userID storage.ScopeID, videoID string) string {
	if e.artifactRepo == nil || e.fileStorage == nil {
		return ""
	}
	artifacts, _, err := e.artifactRepo.GetArtifacts(storage.ArtifactFilter{
		UserID:             userID,
		FileType:           "document",
		OriginalNamePrefix: watchNotesPrefix + videoID,
	}, maxSavedNotesParts, 0)
	if err != nil {
		e.logger.Warn("watch_video: failed to look up saved notes", "user_id", userID, "video_id", videoID, "error", err)
		return ""
	}
	slices.Reverse(artifacts) // repository returns newest first

	var parts []string
	for _, a := range artifacts {
		if !isNotesName(a.OriginalName, videoID) {
			continue
		}
		data, err := e.fileStorage.ReadFile(ctx, a.FilePath)
		if err != nil {
			e.logger.Warn("watch_video: failed to read saved notes", "user_id", userID, "artifact_id", a.ID, "error", err)
			continue
		}
		parts = append(parts, strings.TrimSpace(string(data)))
	}
	return strings.Join(parts, "\n\n---\n\n")
}

// isNotesName guards the prefix match: youtube_<id>.md or youtube_<id>_<ts>.md.
// A bare prefix would also accept another id that merely starts with this one.
func isNotesName(name, videoID string) bool {
	base := watchNotesPrefix + videoID
	return name == base+".md" || (strings.HasPrefix(name, base+"_") && strings.HasSuffix(name, ".md"))
}

// saveNotes stores the notes as a markdown artifact and links it to the
// current user message. Returns 0 when nothing was saved: storage is not
// wired, the user is in privacy mode, or a write failed. Saving is best
// effort — the user still gets the answer.
func (e *ToolExecutor) saveNotes(ctx context.Context, userID storage.ScopeID, video youTubeVideo, question string, rewatch bool, notes string) int64 {
	if e.artifactRepo == nil || e.fileStorage == nil {
		return 0
	}
	if e.userRepo != nil {
		if enabled, err := e.userRepo.GetPrivacyMode(userID); err == nil && enabled {
			return 0
		}
	}

	now := time.Now().UTC()
	name := watchNotesPrefix + video.ID + ".md"
	if rewatch {
		name = fmt.Sprintf("%s%s_%s.md", watchNotesPrefix, video.ID, now.Format("20060102T150405Z"))
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# YouTube video notes\n\nSource: %s\nWatched: %s\n", video.CanonicalURL(), now.Format("2006-01-02"))
	if question != "" {
		fmt.Fprintf(&b, "Question: %s\n", question)
	}
	b.WriteString("\n---\n\n")
	b.WriteString(notes)
	b.WriteString("\n")
	content := b.String()

	saved, err := e.fileStorage.SaveFile(ctx, userID, bytes.NewReader([]byte(content)), name)
	if err != nil {
		e.logger.Warn("watch_video: failed to save notes", "user_id", userID, "video_id", video.ID, "error", err)
		return 0
	}

	userContext := video.CanonicalURL()
	if question != "" {
		userContext += "\n" + question
	}
	artifact := storage.Artifact{
		UserID:       userID,
		FileType:     "document",
		FilePath:     saved.Path,
		FileSize:     saved.Size,
		MimeType:     "text/markdown",
		OriginalName: name,
		ContentHash:  saved.ContentHash,
		State:        "pending",
		UserContext:  strPtr(userContext),
	}
	if msgID := e.currentUserMessageID(userID); msgID > 0 {
		artifact.MessageID = msgID
	}
	id, err := e.artifactRepo.AddArtifact(artifact)
	if err != nil {
		// Identical notes (same bytes) already exist: UNIQUE(user_id, content_hash).
		e.logger.Warn("watch_video: failed to create notes artifact", "user_id", userID, "video_id", video.ID, "error", err)
		return 0
	}
	return id
}

// currentUserMessageID returns the id of the newest history row when it is
// the user's message — the turn that asked to watch. Linking the notes to it
// lets session-aware retrieval offer them on the next turns.
func (e *ToolExecutor) currentUserMessageID(userID storage.ScopeID) int64 {
	if e.msgRepo == nil {
		return 0
	}
	recent, err := e.msgRepo.GetRecentHistory(userID, 1)
	if err != nil || len(recent) == 0 || recent[0].Role != "user" {
		return 0
	}
	return recent[0].ID
}

// formatFreshNotes wraps freshly written notes for the chat model.
func formatFreshNotes(canonical, notes string) string {
	return fmt.Sprintf("**Video:** %s\n\n---\n\n%s\n\n"+
		"<source note=\"These are notes from watching the video just now; they are saved, so follow-up questions about this video can call watch_video again without rewatch to get them back. When linking the video, use ONLY this URL.\">%s</source>",
		canonical, notes, canonical)
}

// formatSavedNotes wraps notes loaded from storage for the chat model.
func formatSavedNotes(canonical, saved string) string {
	return fmt.Sprintf("**Video:** %s\n\n"+
		"These are SAVED notes from an earlier viewing of this video (no new viewing happened). "+
		"If they do not cover what the user asks — a detail, a moment, something visual — call watch_video again with rewatch=true and a specific question.\n\n---\n\n%s\n\n"+
		"<source note=\"When linking the video, use ONLY this URL.\">%s</source>",
		canonical, saved, canonical)
}

// classifyWatchError maps an LLM client error to a watch failure kind. The
// client error text carries the provider's raw body, which is the only place
// Gemini's PERMISSION_DENIED shows up.
func classifyWatchError(err error) watchErrorKind {
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "context deadline exceeded") || strings.Contains(msg, "timeout"):
		return watchErrTimeout
	case strings.Contains(msg, "permission_denied") || strings.Contains(msg, "does not have permission") ||
		strings.Contains(msg, "video is unavailable"):
		return watchErrUnavailable
	case (strings.Contains(msg, "context") && strings.Contains(msg, "length")) ||
		strings.Contains(msg, "too many tokens") || strings.Contains(msg, "exceeds the maximum"):
		return watchErrTooLong
	default:
		return watchErrUpstream
	}
}

// watchFailureContent is the model-facing message for a failed watch.
func watchFailureContent(canonical string, kind watchErrorKind) string {
	switch kind {
	case watchErrUnavailable:
		return fmt.Sprintf("WATCH FAILED: the video %s cannot be opened — it is private, restricted, deleted, or the link is wrong. "+
			"Do NOT retry and do NOT look for its content via internet_search or read_url. "+
			"Tell the user honestly; if the video exists, suggest checking that it is public or unlisted, not private.", canonical)
	case watchErrTooLong:
		return fmt.Sprintf("WATCH FAILED: the video %s is too long to watch in one go (the limit is roughly 2.5 hours). "+
			"Do NOT retry — tell the user and offer to help with a shorter video or a specific part they describe.", canonical)
	case watchErrTimeout:
		return fmt.Sprintf("WATCH FAILED: watching %s took too long. Do NOT retry in this reply — tell the user it did not finish and they can ask again.", canonical)
	case watchErrEmpty:
		return fmt.Sprintf("WATCH FAILED: the model watched %s but returned no notes. Do NOT retry in this reply — tell the user honestly.", canonical)
	default:
		return fmt.Sprintf("WATCH FAILED: the video service returned an error for %s. You may retry ONCE; if it fails again, tell the user honestly.", canonical)
	}
}

// logWatch records the call in agent_logs (agent type "video_watcher") for
// the /ui/agents/video_watcher page. resp is nil on cache hits and errors.
func (e *ToolExecutor) logWatch(ctx context.Context, cc CallContext, url, question, model, output string, resp *llm.ChatCompletionResponse, duration time.Duration, meta map[string]any, err error) {
	if e.agentLogger == nil {
		return
	}
	input := url
	if question != "" {
		input += "\n" + question
	}
	entry := agentlog.Entry{
		UserID:         cc.UserID,
		AgentType:      agentlog.AgentVideoWatcher,
		InputPrompt:    input,
		OutputResponse: output,
		Model:          model,
		DurationMs:     int(duration.Milliseconds()),
		Metadata:       meta,
		Success:        err == nil,
	}
	if resp != nil {
		entry.InputContext = resp.DebugRequestBody
		entry.OutputContext = resp.DebugResponseBody
		entry.PromptTokens = resp.Usage.PromptTokens
		entry.CompletionTokens = resp.Usage.CompletionTokens
		entry.TotalCost = resp.Usage.Cost
	}
	if err != nil {
		entry.ErrorMessage = err.Error()
	}
	e.agentLogger.Log(ctx, entry)
}
