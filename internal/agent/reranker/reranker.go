package reranker

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"log/slog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	oteltrace "go.opentelemetry.io/otel/trace"

	"github.com/runixer/laplaced/internal/agent"
	"github.com/runixer/laplaced/internal/agent/prompts"
	"github.com/runixer/laplaced/internal/agentlog"
	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/i18n"
	"github.com/runixer/laplaced/internal/llm"
	"github.com/runixer/laplaced/internal/obs"
	"github.com/runixer/laplaced/internal/storage"
)

// Reranker uses tool calls to select the most relevant topics from vector search candidates.
type Reranker struct {
	client      llm.Client
	cfg         *config.Config
	logger      *slog.Logger
	translator  *i18n.Translator
	msgRepo     MessageRepository
	agentLogger *agentlog.Logger
}

type rerankRunStats struct {
	toolCallRounds int
	llmCalls       int
	// llmAttempts counts agent-level CreateChatCompletion invocations. The LLM
	// client's transport retries are reported separately as llm.attempts.
	llmAttempts          int
	forcedFinalization   bool
	explorationExhausted bool
	tokens               agent.TokenUsage
}

// New creates a new Reranker agent.
func New(
	client llm.Client,
	cfg *config.Config,
	logger *slog.Logger,
	translator *i18n.Translator,
	msgRepo MessageRepository,
	agentLogger *agentlog.Logger,
) *Reranker {
	return &Reranker{
		client:      client,
		cfg:         cfg,
		logger:      logger.With("component", "reranker"),
		translator:  translator,
		msgRepo:     msgRepo,
		agentLogger: agentLogger,
	}
}

// Type returns the agent type.
func (r *Reranker) Type() agent.AgentType {
	return agent.TypeReranker
}

// Capabilities returns the agent's capabilities.
func (r *Reranker) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		IsAgentic:    true,
		OutputFormat: "json",
	}
}

// Description returns a human-readable description.
func (r *Reranker) Description() string {
	return "Selects relevant topics from candidates using tool calls"
}

// Execute runs the reranker with the given request.
// Required params: candidates, contextualized_query, original_query, current_messages
// Optional params: media_parts, person_candidates (v0.5.1), artifact_candidates (v0.6.0)
// Uses SharedContext for user_profile and recent_topics if available.
func (r *Reranker) Execute(ctx context.Context, req *agent.Request) (*agent.Response, error) {
	// Extract parameters
	candidates, ok := req.Params[ParamCandidates].([]Candidate)
	if !ok {
		return nil, fmt.Errorf("candidates parameter required")
	}

	// v0.5.1: Optional person candidates
	personCandidates, _ := req.Params[ParamPersonCandidates].([]PersonCandidate)
	// v0.6.0: Optional artifact candidates
	artifactCandidates, _ := req.Params[ParamArtifactCandidates].([]ArtifactCandidate)
	// Optional open-project candidates
	projectCandidates, _ := req.Params[ParamProjectCandidates].([]ProjectCandidate)

	contextualizedQuery, _ := req.Params[ParamContextualizedQuery].(string)
	originalQuery, _ := req.Params[ParamOriginalQuery].(string)
	currentMessages, _ := req.Params[ParamCurrentMessages].(string)
	mediaParts, _ := req.Params[ParamMediaParts].([]interface{})

	// Get user profile and recent topics from SharedContext
	userProfile, recentTopics, _ := agent.GetSharedContext(ctx, req)
	userID := agent.GetUserID(req)

	referenceTime := agent.ReferenceTime(ctx, req)
	if referenceTime.IsZero() {
		referenceTime = time.Now()
	}
	startedAt := time.Now()
	runStats := &rerankRunStats{}
	result, fallbackReason, inputTokensEstimated, err := r.rerank(ctx, userID, candidates, personCandidates, artifactCandidates, projectCandidates, contextualizedQuery, originalQuery, currentMessages, userProfile, recentTopics, mediaParts, referenceTime, runStats)
	if err != nil {
		return nil, err
	}

	return &agent.Response{
		Structured: result,
		Duration:   time.Since(startedAt),
		Tokens:     runStats.tokens,
		Metadata: map[string]any{
			"topics_count":    len(result.Topics),
			"people_count":    len(result.People),
			"artifacts_count": len(result.Artifacts),
			"projects_count":  len(result.Projects),
			// Non-empty when the result came from a fallback path (model_empty,
			// llm_error, ...). Matches the reranker.fallback_reason span
			// attribute; the rag layer turns it into a Prometheus counter.
			"fallback_reason":        fallbackReason,
			"input_tokens_estimated": inputTokensEstimated,
			"forced_finalization":    runStats.forcedFinalization,
			"exploration_exhausted":  runStats.explorationExhausted,
			"tool_calls":             runStats.toolCallRounds,
			"tool_call_rounds":       runStats.toolCallRounds,
			"llm_calls":              runStats.llmCalls,
			"llm_attempts":           runStats.llmAttempts,
		},
	}, nil
}

// rerank is the main reranking logic.
//
// Complexity: MEDIUM-HIGH (CC=42) - agentic loop with tool calls, fallbacks, error handling
// Dependencies: orClient, cfg
// Side effects: Logs to agentlog
// Error handling: Returns fallback result on timeout/API error
//
// Uses agentic loop with tool calls to select relevant topics, people, and artifacts.
// The second return value is the fallback reason ("" when the model's own
// selection was used) — the same value recorded on the span.
func (r *Reranker) rerank(
	ctx context.Context,
	userID storage.ScopeID,
	candidates []Candidate,
	personCandidates []PersonCandidate,
	artifactCandidates []ArtifactCandidate,
	projectCandidates []ProjectCandidate,
	contextualizedQuery string,
	originalQuery string,
	currentMessages string,
	userProfile string,
	recentTopics string,
	mediaParts []interface{},
	referenceTime time.Time,
	runStats *rerankRunStats,
) (*Result, string, int, error) {
	ctx = agent.WithAgentType(ctx, agent.TypeReranker)
	cfg := r.cfg.Agents.Reranker

	// Tracing-observable state hoisted here so the deferred End() sees the
	// right values regardless of which internal return fires. tr stays nil
	// if we bail out via the "disabled or empty candidates" shortcut.
	var (
		iterations           int
		llmAttempts          int
		forcedFinalization   bool
		explorationExhausted bool
		// jsonRetry is set when a round offered tools (no JSON mode) and the
		// model answered with unparseable text: the next request is the final
		// JSON-mode one instead of a fallback.
		jsonRetry bool
		tr        *trace
	)
	ctx, span := otel.Tracer("github.com/runixer/laplaced/internal/agent/reranker").Start(
		ctx, "reranker.Execute",
		oteltrace.WithAttributes(attribute.String("user.id", string(userID))),
	)
	// Bind reranker's own trace/span ids onto the local logger so every
	// downstream slog line in this method correlates to *this* span (not
	// the bot's root span). The reranker creates its own span above, so
	// re-deriving here gives the more specific scope.
	logger := obs.LoggerWithSpan(ctx, r.logger)
	// Pre-compute the session-input count before the main loop so even
	// fallback paths (timeout, disabled, all-empty shortcut) emit it.
	sessionInputCount := 0
	for _, c := range artifactCandidates {
		if c.IsSession {
			sessionInputCount++
		}
	}

	defer func() {
		reason := ""
		var (
			llmCalls                              int
			costUSD                               float64
			promptTokens, completionTokens        int
			totalCost                             *float64
			rawTopics, rawPeople, rawArtifacts    int
			keptTopics, keptPeople, keptArtifacts int
			keptArtifactsSession                  int
			sessionIDRecovered                    int
			rawProjects, keptProjects             int
		)
		if tr != nil {
			reason = tr.fallbackReason
			rawTopics = tr.modelRawTopics
			rawPeople = tr.modelRawPeople
			rawArtifacts = tr.modelRawArtifacts
			keptTopics = tr.modelKeptTopics
			keptPeople = tr.modelKeptPeople
			keptArtifacts = tr.modelKeptArtifacts
			keptArtifactsSession = tr.modelKeptArtifactsSession
			rawProjects = tr.modelRawProjects
			keptProjects = tr.modelKeptProjects
			sessionIDRecovered = tr.sessionIDRecovered
			if tr.tracker != nil {
				llmCalls = tr.tracker.TurnCount()
				costUSD = tr.tracker.TotalCostValue()
				promptTokens, completionTokens = tr.tracker.TotalTokens()
				totalCost = tr.tracker.TotalCost()
			}
		}
		if runStats != nil {
			runStats.toolCallRounds = iterations
			runStats.llmCalls = llmCalls
			runStats.llmAttempts = llmAttempts
			runStats.forcedFinalization = forcedFinalization
			runStats.explorationExhausted = explorationExhausted
			runStats.tokens = agent.TokenUsage{
				Prompt:     promptTokens,
				Completion: completionTokens,
				Total:      promptTokens + completionTokens,
			}
			if totalCost != nil {
				cost := *totalCost
				runStats.tokens.Cost = &cost
			}
		}
		span.SetAttributes(
			attribute.Int("reranker.tool_calls", iterations),
			attribute.Int("reranker.tool_call_rounds", iterations),
			attribute.Int("reranker.llm_calls", llmCalls),
			attribute.Int("reranker.llm_attempts", llmAttempts),
			attribute.Bool("reranker.forced_finalization", forcedFinalization),
			attribute.Bool("reranker.exploration_exhausted", explorationExhausted),
			attribute.Bool("reranker.json_retry", jsonRetry),
			attribute.String("reranker.fallback_reason", reason),
			attribute.Int("reranker.candidates_in.topics", len(candidates)),
			attribute.Int("reranker.candidates_in.people", len(personCandidates)),
			attribute.Int("reranker.candidates_in.artifacts", len(artifactCandidates)),
			attribute.Int("reranker.candidates_in.artifacts.session", sessionInputCount),
			attribute.Int("reranker.candidates_in.media", len(mediaParts)),
			attribute.Int("reranker.candidates_in.projects", len(projectCandidates)),
			attribute.Int("reranker.model_raw_count.projects", rawProjects),
			attribute.Int("reranker.model_kept.projects", keptProjects),
			attribute.Int("reranker.model_raw_count.topics", rawTopics),
			attribute.Int("reranker.model_raw_count.people", rawPeople),
			attribute.Int("reranker.model_raw_count.artifacts", rawArtifacts),
			attribute.Int("reranker.model_kept.topics", keptTopics),
			attribute.Int("reranker.model_kept.people", keptPeople),
			attribute.Int("reranker.model_kept.artifacts", keptArtifacts),
			attribute.Int("reranker.model_kept.artifacts.session", keptArtifactsSession),
			attribute.Int("reranker.session_id_recovered", sessionIDRecovered),
			attribute.Float64("reranker.cost_usd", costUSD),
		)
		if obs.ContentEnabled() {
			if originalQuery != "" {
				obs.RecordContent(span, "reranker.raw_query", originalQuery)
			}
			if contextualizedQuery != "" {
				obs.RecordContent(span, "reranker.enriched_query", contextualizedQuery)
			}
			// Shared context that lands in the system prompt — captured so a
			// faithful replay can reconstruct the exact reranker input without
			// drifting through the live DB at replay time.
			if userProfile != "" {
				obs.RecordContent(span, "reranker.user_profile", userProfile)
			}
			if recentTopics != "" {
				obs.RecordContent(span, "reranker.recent_topics", recentTopics)
			}
			if len(candidates) > 0 {
				obs.RecordContent(span, "reranker.candidates_input",
					formatCandidatesForReranker(candidates))
			}
			if len(projectCandidates) > 0 {
				obs.RecordContent(span, "reranker.project_candidates_input",
					formatProjectCandidates(projectCandidates))
			}
			if len(personCandidates) > 0 {
				obs.RecordContent(span, "reranker.people_candidates_input",
					FormatPeopleForReranker(personCandidates))
			}
			if len(artifactCandidates) > 0 {
				obs.RecordContent(span, "reranker.artifacts_candidates_input",
					formatArtifactCandidates(artifactCandidates))
			}
			// Multimodal inputs (images, voice, PDFs). Recorded as metadata +
			// content_hash so a faithful replay can re-fetch the file from
			// artifact storage by hash without the trace carrying base64.
			if len(mediaParts) > 0 {
				if body := agent.FormatMediaParts(mediaParts, ""); body != "" {
					obs.RecordContent(span, "reranker.media_parts", body)
				}
			}
			if tr != nil && len(tr.selectedTopics) > 0 {
				if body, err := json.Marshal(tr.selectedTopics); err == nil {
					obs.RecordContent(span, "reranker.selection_reasons", string(body))
				}
			}
		}
		// Reranker NEVER surfaces as span Error: it always returns a result
		// (LLM failures are reflected via fallback_reason). No ObserveErr.
		span.End()
	}()

	// v0.6.0: Use LLM reranking if we have any candidates (topics, people, or artifacts)
	// Only fallback immediately if ALL candidate lists are empty
	if !cfg.Enabled || (len(candidates) == 0 && len(personCandidates) == 0 && len(artifactCandidates) == 0 && len(projectCandidates) == 0) {
		return fallbackToVectorTop(r.cfg, candidates, personCandidates, artifactCandidates, cfg.Topics.Max, logger), "", 0, nil
	}

	// Parse timeouts
	timeout, err := time.ParseDuration(cfg.Timeout)
	if err != nil {
		timeout = 20 * time.Second
	}

	turnTimeout, err := time.ParseDuration(cfg.TurnTimeout)
	if err != nil || turnTimeout <= 0 {
		turnTimeout = timeout / time.Duration(cfg.MaxToolCalls+1)
	}

	// Determine thinking level
	thinkingLevel := cfg.ThinkingLevel
	if thinkingLevel == "" {
		thinkingLevel = "minimal"
	}

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	st := &state{}
	tr = &trace{
		tracker:                      agentlog.NewTurnTracker(),
		candidatesInArtifactsSession: sessionInputCount,
	}
	startTime := time.Now()

	// v0.5.1: Build person candidate map
	peopleMap := buildPeopleMap(personCandidates)
	// v0.6.0: Build artifact candidate map
	artifactsMap := buildArtifactsMap(artifactCandidates)
	projectsMap := make(map[int64]ProjectCandidate, len(projectCandidates))
	for _, pc := range projectCandidates {
		projectsMap[pc.ProjectID] = pc
	}
	maxProjects := r.cfg.Projects.GetMaxCardsInContext()

	// Build initial prompt
	lang := r.cfg.Bot.Language
	selectCandidatesMax := cfg.Topics.CandidatesLimit / 2
	if selectCandidatesMax < cfg.Topics.Max*2 {
		selectCandidatesMax = cfg.Topics.Max * 2
	}

	systemPrompt, err := r.translator.GetTemplate(lang, "rag.reranker_system_prompt", prompts.RerankerParams{
		Profile:       userProfile,
		RecentTopics:  recentTopics,
		MaxTopics:     cfg.Topics.Max,
		MinCandidates: cfg.Topics.Max,
		MaxCandidates: selectCandidatesMax,
		MaxPeople:     cfg.People.Max,
		MaxArtifacts:  cfg.Artifacts.Max,
		HasProjects:   len(projectCandidates) > 0,
		MaxProjects:   maxProjects,
	})
	if err != nil {
		return nil, "", 0, fmt.Errorf("failed to build reranker system prompt: %w", err)
	}

	peopleCandidatesList := FormatPeopleForReranker(personCandidates)
	artifactsCandidatesList := formatArtifactCandidates(artifactCandidates)
	projectCandidatesList := formatProjectCandidates(projectCandidates)
	buildUserPrompt := func(topicCandidates []Candidate) (string, error) {
		return r.translator.GetTemplate(lang, "rag.reranker_user_prompt", prompts.RerankerUserParams{
			Date:               referenceTime.Format("2006-01-02"),
			Query:              originalQuery,
			EnrichedQuery:      contextualizedQuery,
			CurrentMessages:    currentMessages,
			Candidates:         formatCandidatesForReranker(topicCandidates),
			PeopleCandidates:   peopleCandidatesList,
			ArtifactCandidates: artifactsCandidatesList,
			ProjectCandidates:  projectCandidatesList,
		})
	}

	userPrompt, err := buildUserPrompt(candidates)
	if err != nil {
		return nil, "", 0, fmt.Errorf("failed to build reranker user prompt: %w", err)
	}
	for cfg.InputTokenBudget > 0 && len(candidates) > 0 &&
		estimateRerankerInputTokens(systemPrompt, userPrompt, mediaParts, r.translator.Get(lang, "rag.reranker_media_instruction")) > cfg.InputTokenBudget {
		candidates = candidates[:len(candidates)-1]
		userPrompt, err = buildUserPrompt(candidates)
		if err != nil {
			return nil, "", 0, fmt.Errorf("failed to rebuild budgeted reranker user prompt: %w", err)
		}
	}

	candidateMap := buildCandidateMap(candidates)
	tr.candidates = tr.candidates[:0]
	for _, c := range candidates {
		tr.candidates = append(tr.candidates, storage.RerankerCandidate{
			TopicID: c.TopicID, Summary: c.Topic.Summary, Score: c.Score,
			Date: c.Topic.CreatedAt.Format("2006-01-02"), MessageCount: c.MessageCount, SizeChars: c.SizeChars,
		})
	}

	tr.systemPrompt = systemPrompt
	tr.userPrompt = userPrompt

	// Define tool
	tools := []llm.Tool{
		{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        "get_topics_content",
				Description: r.translator.Get(lang, "rag.reranker_tool_description"),
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"topic_ids": map[string]any{
							"type":        "array",
							"items":       map[string]any{"type": "integer"},
							"description": r.translator.Get(lang, "rag.reranker_tool_param_description"),
						},
					},
					"required": []string{"topic_ids"},
				},
			},
		},
	}

	// Build user message content
	var userMessageContent interface{}
	if len(mediaParts) > 0 {
		// Add media instruction
		mediaInstruction := r.translator.Get(lang, "rag.reranker_media_instruction")
		promptWithMedia := userPrompt
		if mediaInstruction != "" {
			promptWithMedia = userPrompt + "\n\n" + mediaInstruction
		}
		parts := []interface{}{
			llm.TextPart{Type: "text", Text: promptWithMedia},
		}
		parts = append(parts, mediaParts...)
		userMessageContent = parts
	} else {
		userMessageContent = userPrompt
	}

	messages := []llm.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: userMessageContent},
	}
	inputTokensEstimated := llm.EstimateMessagesTokens(messages)

	// Agentic loop
	iterations = 0

	for {
		var toolChoice any
		var responseFormat interface{}
		requestTools := tools
		capReached := iterations >= cfg.MaxToolCalls
		// finalReason says why this request withholds the tool; "" means an
		// exploration round that offers it.
		finalReason := ""
		switch {
		case capReached:
			finalReason = "tool_round_cap"
		case explorationExhausted:
			finalReason = "exploration_exhausted"
		case jsonRetry:
			finalReason = "json_retry"
		case len(candidates) == 0:
			finalReason = "no_topic_candidates"
		}

		// tool_choice "auto" instead of forcing get_topics_content — forced selection
		// (named/required) is flaky through litellm+thinking; "auto" reliably calls the tool given
		// an explicit prompt, and the existing fallback (no tool call → vector top-5) covers the rest.
		//
		// A request either offers the tool or asks for JSON, never both. With tools and
		// response_format json_object together, flash-lite calls the tool every round, with
		// invented or empty IDs, until the cap, and Gemini intermittently rejects the pair
		// with a 400. Exploration rounds therefore use tool_choice "auto" without JSON mode
		// (a direct answer is parsed leniently), and every request that withholds the tool
		// asks for JSON: no topic candidates, cap reached, exploration exhausted, or a retry
		// after an exploration round answered with unparseable text.
		//
		// MaxToolCalls limits exploration, not synthesis: the final request sees
		// the last tool result but cannot start another tool round. With no
		// topic candidates there is nothing for get_topics_content to load.
		if finalReason != "" {
			forcedFinalization = capReached
			requestTools = nil
			responseFormat = llm.ResponseFormat{Type: "json_object"}
		} else {
			toolChoice = "auto"
		}
		toolsOffered := requestTools != nil
		requestMessages := messages
		if !toolsOffered {
			requestMessages = flattenToolTranscript(messages,
				func(topics string) string {
					return r.translator.Get(lang, "rag.reranker_transcript_requested", topics)
				},
				r.translator.Get(lang, "rag.reranker_transcript_result"),
			)
		}

		llmAttempts++
		tr.tracker.StartTurn()

		turnCtx, turnCancel := context.WithTimeout(ctx, turnTimeout)

		reasoning := llm.ReasoningFor(thinkingLevel)

		resp, err := r.client.CreateChatCompletion(turnCtx, llm.ChatCompletionRequest{
			Model:      cfg.GetModel(r.cfg.Agents.Default.Model),
			Messages:   requestMessages,
			Tools:      requestTools,
			ToolChoice: toolChoice,
			// NOTE: response-healing plugin breaks reasoning visibility when combined with json_object format.
			// Reasoning works correctly without plugins.
			ResponseFormat: responseFormat,
			Reasoning:      reasoning,
			UserID:         string(userID),
		})
		turnCancel()

		if err != nil {
			fallbackReason := "llm_error"
			if ctx.Err() == context.DeadlineExceeded {
				fallbackReason = "timeout"
			} else if turnCtx.Err() == context.DeadlineExceeded {
				fallbackReason = "turn_timeout"
			}
			logger.Warn("reranker LLM call failed",
				"error", err,
				"tool_calls", iterations,
				"reason", fallbackReason,
			)
			tr.fallbackReason = fallbackReason
			result := fallbackFromState(r.cfg, st, candidates, personCandidates, artifactCandidates, cfg.Topics.Max, logger)
			tr.selectedTopics = result.Topics
			tr.selectedPeople = result.People
			tr.selectedArtifacts = result.Artifacts
			saveTrace(ctx, r.agentLogger, logger, userID, originalQuery, contextualizedQuery, tr, startTime, cfg.GetModel(r.cfg.Agents.Default.Model))
			return result, tr.fallbackReason, inputTokensEstimated, nil
		}

		tr.tracker.EndTurn(
			resp.DebugRequestBody,
			resp.DebugResponseBody,
			resp.Usage.PromptTokens,
			resp.Usage.CompletionTokens,
			resp.Usage.Cost,
		)

		if len(resp.Choices) == 0 {
			logger.Warn("reranker got empty response")
			tr.fallbackReason = "empty_response"
			result := fallbackFromState(r.cfg, st, candidates, personCandidates, artifactCandidates, cfg.Topics.Max, logger)
			tr.selectedTopics = result.Topics
			tr.selectedPeople = result.People
			tr.selectedArtifacts = result.Artifacts
			saveTrace(ctx, r.agentLogger, logger, userID, originalQuery, contextualizedQuery, tr, startTime, cfg.GetModel(r.cfg.Agents.Default.Model))
			return result, tr.fallbackReason, inputTokensEstimated, nil
		}

		choice := resp.Choices[0]

		// Log and collect reasoning details
		if choice.Message.ReasoningDetails != nil {
			reasoningText := extractReasoningText(choice.Message.ReasoningDetails)
			logger.Debug("reranker reasoning",
				"user_id", userID,
				"iteration", iterations+1,
				"reasoning", llm.FilterReasoningForLog(choice.Message.ReasoningDetails),
			)
			if reasoningText != "" {
				tr.reasoning = append(tr.reasoning, ReasoningEntry{
					Iteration: iterations + 1,
					Text:      reasoningText,
				})
			}
		}

		// Check for tool calls
		if len(choice.Message.ToolCalls) > 0 {
			if !toolsOffered {
				logger.Warn("reranker returned tool calls although no tools were offered",
					"tool_calls", len(choice.Message.ToolCalls),
					"final_request_reason", finalReason,
				)
				tr.fallbackReason = "protocol_violation"
				result := fallbackFromState(r.cfg, st, candidates, personCandidates, artifactCandidates, cfg.Topics.Max, logger)
				tr.selectedTopics = result.Topics
				tr.selectedPeople = result.People
				tr.selectedArtifacts = result.Artifacts
				saveTrace(ctx, r.agentLogger, logger, userID, originalQuery, contextualizedQuery, tr, startTime, cfg.GetModel(r.cfg.Agents.Default.Model))
				return result, tr.fallbackReason, inputTokensEstimated, nil
			}
			if err := validateToolCallIDs(choice.Message.ToolCalls); err != nil {
				logger.Warn("reranker received invalid tool call IDs", "error", err)
				tr.fallbackReason = "protocol_violation"
				result := fallbackFromState(r.cfg, st, candidates, personCandidates, artifactCandidates, cfg.Topics.Max, logger)
				tr.selectedTopics = result.Topics
				tr.selectedPeople = result.People
				tr.selectedArtifacts = result.Artifacts
				saveTrace(ctx, r.agentLogger, logger, userID, originalQuery, contextualizedQuery, tr, startTime, cfg.GetModel(r.cfg.Agents.Default.Model))
				return result, tr.fallbackReason, inputTokensEstimated, nil
			}

			iterations++

			var toolResults []llm.Message
			toolCall := storage.RerankerToolCall{Iteration: iterations}

			for _, tc := range choice.Message.ToolCalls {
				toolResult := llm.Message{
					Role:       "tool",
					ToolCallID: tc.ID,
				}

				switch tc.Function.Name {
				case "get_topics_content":
					ids, err := parseToolCallIDs(tc.Function.Arguments)
					if err != nil {
						logger.Warn("failed to parse tool call arguments",
							"tool", tc.Function.Name,
							"tool_call_id", tc.ID,
							"error", err,
						)
						toolResult.Content = "Error: topic_ids must contain only integer IDs or Topic:N IDs."
					} else {
						// Keep only real candidates in fallback state. Raw requested
						// IDs still remain in toolCall.TopicIDs for diagnostics.
						for _, id := range ids {
							if _, ok := candidateMap[id]; !ok {
								continue
							}
							isDuplicate := false
							for _, existing := range st.requestedIDs {
								if existing == id {
									isDuplicate = true
									break
								}
							}
							if !isDuplicate {
								st.requestedIDs = append(st.requestedIDs, id)
							}
						}

						toolCall.TopicIDs = append(toolCall.TopicIDs, ids...)
						for _, id := range ids {
							if c, ok := candidateMap[id]; ok {
								toolCall.Topics = append(toolCall.Topics, storage.RerankerToolCallTopic{
									ID:      id,
									Summary: c.Topic.Summary,
								})
							}
						}

						toolResult.Content = loadTopicsContent(ctx, userID, ids, candidateMap, r.msgRepo, logger, tr)
						if toolResult.Content == "" {
							toolResult.Content = "No requested topic content was available."
						}
					}
				default:
					logger.Warn("reranker received unknown tool call",
						"tool", tc.Function.Name,
						"tool_call_id", tc.ID,
					)
					toolResult.Content = "Error: unknown reranker tool; use get_topics_content."
				}

				// Keep the transcript valid for every provider: each assistant
				// tool call is followed by exactly one result with the same ID,
				// even when dispatch or argument parsing fails.
				toolResults = append(toolResults, toolResult)
			}

			tr.toolCalls = append(tr.toolCalls, toolCall)
			if len(toolCall.Topics) == 0 {
				// Empty or all-invalid request: another exploration round cannot
				// help, so the next request is the final JSON one without tools.
				explorationExhausted = true
				logger.Debug("reranker exploration exhausted",
					"iteration", iterations,
					"requested_ids", toolCall.TopicIDs,
				)
			}

			span.AddEvent("reranker.tool_call",
				oteltrace.WithAttributes(
					attribute.Int("iteration", iterations),
					attribute.Int64Slice("requested_ids", toolCall.TopicIDs),
					attribute.Int("requested_count", len(toolCall.TopicIDs)),
					attribute.Int("valid_count", len(toolCall.Topics)),
				),
			)

			messages = append(messages, llm.Message{
				Role:             "assistant",
				Content:          choice.Message.Content,
				ToolCalls:        choice.Message.ToolCalls,
				ReasoningDetails: choice.Message.ReasoningDetails,
			})
			messages = append(messages, toolResults...)
			continue
		}

		// No tool calls — this is the final JSON response.
		//
		// get_topics_content is OPTIONAL: the model may call it to read full topic
		// bodies before selecting, but it is never required. (v0.4.3 forced it and
		// treated a tool-less response as a "protocol violation" → vector-top
		// fallback — a leftover from the topics-only era. Forced tool_choice is
		// unreliable on OpenAI-compatible backends anyway (litellm/Qwen, Phase 0),
		// and discarding a valid selection dropped the model's artifact/people
		// picks, e.g. just-sent session images.) We honor whatever the model
		// returns: a non-empty selection is used; an empty one means "nothing
		// relevant" (respected, same as the post-tool-call path). Only an
		// unparseable response falls back.
		result, err := parseResponse(choice.Message.Content, logger)
		if err != nil && toolsOffered {
			// An exploration round is not in JSON mode, so the model may answer
			// in prose (sometimes it answers the user's question instead of
			// selecting). Ask once more in JSON mode without tools; the prose
			// stays out of the transcript so it isn't continued.
			logger.Info("reranker answered without JSON, retrying in JSON mode",
				"error", err, "tool_calls", iterations)
			jsonRetry = true
			continue
		}
		if err != nil {
			logger.Warn("failed to parse reranker response", "error", err, "content", choice.Message.Content)
			tr.fallbackReason = "parse_error"
			fallbackResult := fallbackFromState(r.cfg, st, candidates, personCandidates, artifactCandidates, cfg.Topics.Max, logger)
			tr.selectedTopics = fallbackResult.Topics
			tr.selectedPeople = fallbackResult.People
			tr.selectedArtifacts = fallbackResult.Artifacts
			saveTrace(ctx, r.agentLogger, logger, userID, originalQuery, contextualizedQuery, tr, startTime, cfg.GetModel(r.cfg.Agents.Default.Model))
			return fallbackResult, tr.fallbackReason, inputTokensEstimated, nil
		}

		// Track raw counts BEFORE filtering to distinguish "model explicitly
		// returned empty arrays" (legitimate "nothing relevant") from "model
		// returned IDs that don't match any candidate" (true hallucination).
		tr.modelRawTopics = len(result.Topics)
		tr.modelRawPeople = len(result.People)
		tr.modelRawArtifacts = len(result.Artifacts)
		tr.modelRawProjects = len(result.Projects)
		rawCount := tr.modelRawTopics + tr.modelRawPeople + tr.modelRawArtifacts + tr.modelRawProjects

		// Capture the raw IDs the model returned BEFORE filtering, so the
		// span event below can show the kept-vs-hallucinated split per type.
		rawTopicIDs := collectIDs(result.Topics, func(t TopicSelection) string { return t.ID }, parseTopicID)
		rawPeopleIDs := collectIDs(result.People, func(p PersonSelection) string { return p.ID }, parsePersonID)
		rawArtifactIDs := collectIDs(result.Artifacts, func(a ArtifactSelection) string { return a.ID }, parseArtifactID)
		rawProjectIDs := collectIDs(result.Projects, func(p ProjectSelection) string { return p.ID }, parseProjectID)

		// Validate topics and people
		result = filterValidTopics(userID, result, candidateMap, logger)
		result = filterValidPeople(userID, result, peopleMap, logger)
		// Safety net for the prompt/rendering fix: map session-flavored
		// malformed IDs onto real session candidates before validation drops them.
		result, tr.sessionIDRecovered = recoverSessionArtifactIDs(userID, result, artifactCandidates, logger)
		result = filterValidArtifacts(userID, result, artifactsMap, logger)
		result = filterValidProjects(result, projectsMap, maxProjects)

		tr.modelKeptTopics = len(result.Topics)
		tr.modelKeptPeople = len(result.People)
		tr.modelKeptArtifacts = len(result.Artifacts)
		tr.modelKeptArtifactsSession = countSessionKept(result.Artifacts, artifactsMap)
		tr.modelKeptProjects = len(result.Projects)

		keptTopicIDs := collectIDs(result.Topics, func(t TopicSelection) string { return t.ID }, parseTopicID)
		keptPeopleIDs := collectIDs(result.People, func(p PersonSelection) string { return p.ID }, parsePersonID)
		keptArtifactIDs := collectIDs(result.Artifacts, func(a ArtifactSelection) string { return a.ID }, parseArtifactID)
		keptProjectIDs := collectIDs(result.Projects, func(p ProjectSelection) string { return p.ID }, parseProjectID)

		// Unconditional span event with the raw/kept/hallucinated split per
		// type. IDs are autoincrement integers — no PII — so this event runs
		// outside the content-recording toggle. It makes the
		// model_empty-vs-all_hallucinated distinction inspectable in Tempo
		// without dropping into SQLite on prod (the workflow that took ~20
		// minutes during the 2026-05-17 investigation).
		span.AddEvent("reranker.model_response", oteltrace.WithAttributes(
			attribute.Int64Slice("raw.topics", rawTopicIDs),
			attribute.Int64Slice("raw.people", rawPeopleIDs),
			attribute.Int64Slice("raw.artifacts", rawArtifactIDs),
			attribute.Int64Slice("kept.topics", keptTopicIDs),
			attribute.Int64Slice("kept.people", keptPeopleIDs),
			attribute.Int64Slice("kept.artifacts", keptArtifactIDs),
			attribute.Int64Slice("hallucinated.topics", diffIDs(rawTopicIDs, keptTopicIDs)),
			attribute.Int64Slice("hallucinated.people", diffIDs(rawPeopleIDs, keptPeopleIDs)),
			attribute.Int64Slice("hallucinated.artifacts", diffIDs(rawArtifactIDs, keptArtifactIDs)),
			attribute.Int64Slice("raw.projects", rawProjectIDs),
			attribute.Int64Slice("kept.projects", keptProjectIDs),
		))
		if len(result.Topics) == 0 && len(result.People) == 0 && len(result.Artifacts) == 0 && len(result.Projects) == 0 {
			// The model gave us a clear "nothing here" answer (either empty
			// arrays or only invalid IDs). Respect it instead of overriding
			// with vector-top — otherwise we leak top-N artifacts/people by
			// raw cosine into the chat prompt despite the model's decision.
			if rawCount == 0 {
				logger.Info("reranker returned empty selection", "user_id", userID)
				tr.fallbackReason = "model_empty"
			} else {
				logger.Warn("reranker returned no valid results (all hallucinated)",
					"user_id", userID, "raw_count", rawCount)
				tr.fallbackReason = "all_hallucinated"
			}
			emptyResult := &Result{}
			tr.selectedTopics = emptyResult.Topics
			tr.selectedPeople = emptyResult.People
			tr.selectedArtifacts = emptyResult.Artifacts
			saveTrace(ctx, r.agentLogger, logger, userID, originalQuery, contextualizedQuery, tr, startTime, cfg.GetModel(r.cfg.Agents.Default.Model))
			return emptyResult, tr.fallbackReason, inputTokensEstimated, nil
		}

		logger.Info("reranker completed",
			"user_id", userID,
			"topic_candidates_in", len(candidates),
			"topics_out", len(result.Topics),
			"people_candidates_in", len(personCandidates),
			"people_out", len(result.People),
			"artifacts_candidates_in", len(artifactCandidates),
			"artifacts_out", len(result.Artifacts),
			"projects_candidates_in", len(projectCandidates),
			"projects_out", len(result.Projects),
			"tool_calls", iterations,
			"duration_ms", int(time.Since(startTime).Milliseconds()),
			"cost_usd", tr.tracker.TotalCostValue(),
		)

		tr.selectedTopics = result.Topics
		tr.selectedProjects = result.Projects
		tr.selectedPeople = result.People
		tr.selectedArtifacts = result.Artifacts
		saveTrace(ctx, r.agentLogger, logger, userID, originalQuery, contextualizedQuery, tr, startTime, cfg.GetModel(r.cfg.Agents.Default.Model))

		return result, tr.fallbackReason, inputTokensEstimated, nil
	}
}

func estimateRerankerInputTokens(systemPrompt, userPrompt string, mediaParts []interface{}, mediaInstruction string) int {
	content := interface{}(userPrompt)
	if len(mediaParts) > 0 {
		if mediaInstruction != "" {
			userPrompt += "\n\n" + mediaInstruction
		}
		parts := []interface{}{llm.TextPart{Type: "text", Text: userPrompt}}
		parts = append(parts, mediaParts...)
		content = parts
	}
	return llm.EstimateMessagesTokens([]llm.Message{
		{Role: "system", Content: systemPrompt},
		{Role: "user", Content: content},
	})
}
