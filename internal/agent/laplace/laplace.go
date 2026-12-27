package laplace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/runixer/laplaced/internal/agent"
	"github.com/runixer/laplaced/internal/agentlog"
	"github.com/runixer/laplaced/internal/artifactdelivery"
	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/files"
	"github.com/runixer/laplaced/internal/i18n"
	"github.com/runixer/laplaced/internal/llm"
	"github.com/runixer/laplaced/internal/obs"
	"github.com/runixer/laplaced/internal/projects"
	"github.com/runixer/laplaced/internal/rag"
	"github.com/runixer/laplaced/internal/storage"
)

const (
	maxEmptyRetries             = 2
	maxGeneratedMediaLayoutRefs = 10
)

// Laplace is the main chat agent that handles user conversations.
type Laplace struct {
	cfg          *config.Config
	orClient     llm.Client
	ragService   rag.Retriever
	msgRepo      storage.MessageRepository
	factRepo     storage.FactRepository
	artifactRepo storage.ArtifactRepository // v0.6.0: For loading full artifact content
	fileStorage  files.Storage              // v0.6.0: blob store for artifact content (nil = artifacts off)
	translator   *i18n.Translator
	agentLogger  *agentlog.Logger
	logger       *slog.Logger
	projects     *projects.Service // project cards; nil = feature off

	// Pre-built tools
	tools []llm.Tool
}

// New creates a new Laplace agent.
func New(
	cfg *config.Config,
	orClient llm.Client,
	ragService rag.Retriever,
	msgRepo storage.MessageRepository,
	factRepo storage.FactRepository,
	artifactRepo storage.ArtifactRepository, // v0.6.0
	translator *i18n.Translator,
	logger *slog.Logger,
) *Laplace {
	return &Laplace{
		cfg:          cfg,
		orClient:     orClient,
		ragService:   ragService,
		msgRepo:      msgRepo,
		factRepo:     factRepo,
		artifactRepo: artifactRepo,
		translator:   translator,
		logger:       logger.With("agent", "laplace"),
		tools:        BuildTools(cfg, translator),
	}
}

// SetFileStorage wires the artifact blob store used to load full artifact
// content into the LLM context. When unset (or artifacts disabled), artifact
// content loading is skipped.
func (l *Laplace) SetFileStorage(fs files.Storage) {
	l.fileStorage = fs
}

// SetProjectService wires project cards into context assembly. Cards are
// injected only while cfg.ProjectsActive() also holds.
func (l *Laplace) SetProjectService(svc *projects.Service) {
	l.projects = svc
}

// SetAgentLogger sets the agent logger for debug logging.
func (l *Laplace) SetAgentLogger(logger *agentlog.Logger) {
	l.agentLogger = logger
}

// Type returns the agent type.
func (l *Laplace) Type() agent.AgentType {
	return agent.TypeLaplace
}

// resolveChatSettings fills the request's unset chat fields from the global
// config, so callers that don't resolve per-sender settings keep the default.
func (l *Laplace) resolveChatSettings(req *Request) config.ChatSettings {
	chat := req.Chat
	if chat.Model == "" {
		chat.Model = l.cfg.Agents.GetChatModel()
	}
	if chat.ThinkingLevel == "" {
		chat.ThinkingLevel = l.cfg.Agents.GetChatThinkingLevel()
	}
	return chat
}

// loggedModel is the model recorded in agent_logs: the one the turn used,
// or the global chat model for responses built outside Execute.
func (l *Laplace) loggedModel(resp *Response) string {
	if resp != nil && resp.Model != "" {
		return resp.Model
	}
	return l.cfg.Agents.GetChatModel()
}

// Execute runs the main chat loop with tool calls.
func (l *Laplace) Execute(ctx context.Context, req *Request, toolHandler ToolHandler) (resp *Response, err error) {
	logger := l.logger.With("user_id", req.UserID)

	// Wrap the entire chat-agent loop in a span so child llm calls,
	// tool dispatches, and artifact-loading events nest under one clear
	// pipeline boundary. Pre-this commit they hung directly off bot.process-
	// MessageGroup which made it hard to tell laplace turns from enricher /
	// reranker calls in TraceQL.
	chat := l.resolveChatSettings(req)
	ctx, span := otel.Tracer("github.com/runixer/laplaced/internal/agent/laplace").Start(
		ctx, "laplace.Execute",
		trace.WithAttributes(
			attribute.String("user.id", string(req.UserID)),
			attribute.Bool("laplace.chat_override", chat.Overridden),
		),
	)
	// Captured by the deferred closure for span attrs. tool/llm counters
	// live with the existing tracker; we copy at end-of-turn into attrs.
	execStart := time.Now()
	var toolIterationsFinal int
	var totalArtifactsLoaded int
	defer func() {
		llmCalls := 0
		costUSD := 0.0
		if resp != nil {
			resp.Model = chat.Model
			llmCalls = resp.TotalTurns
			if resp.TotalCost != nil {
				costUSD = *resp.TotalCost
			}
		}
		span.SetAttributes(
			attribute.Int("laplace.iterations", toolIterationsFinal),
			attribute.Int("laplace.llm_calls", llmCalls),
			attribute.Float64("laplace.cost_usd", costUSD),
			attribute.Int("laplace.artifacts_loaded", totalArtifactsLoaded),
		)
		// Fatal exits (err != nil) never reach the callers' LogExecution —
		// callers only log completed turns — so without this a terminal LLM
		// failure is invisible in agent_logs (success rows only). Covers both
		// fatal shapes: nil resp (context load) and partial resp carrying
		// generated artifacts (LLM failure mid-loop).
		if err != nil && l.agentLogger != nil {
			l.agentLogger.LogError(ctx, req.UserID, agentlog.AgentLaplace, "", nil,
				err.Error(), chat.Model,
				int(time.Since(execStart).Milliseconds()), nil)
		}
		_ = obs.ObserveErr(span, err)
		span.End()
	}()

	// Load context data
	contextData, err := l.loadContextData(ctx, req.UserID, req.RawQuery, req.CurrentMessageParts, req.CurrentArtifactIDs, req.RichOutput)
	if err != nil {
		return nil, fmt.Errorf("failed to load context: %w", err)
	}
	totalArtifactsLoaded = len(contextData.SelectedArtifactIDs)

	// Emit a media inventory event covering BOTH origins of media in the
	// laplace context — current-message attachments and reranker-selected
	// artifacts loaded from storage. Replay reads this to reconstruct the
	// multimodal context without parsing redacted llm.request bodies.
	l.recordMediaParts(ctx, req, contextData)

	// Build initial messages
	enrichedQuery := ""
	if contextData.RAGInfo != nil {
		enrichedQuery = contextData.RAGInfo.EnrichedQuery
	}
	// Surface the enriched query to the caller (e.g. streaming sink shows
	// it as a transient status before the first LLM token arrives). Skipped
	// when enrichment was disabled or returned an empty string.
	if enrichedQuery != "" && req.OnRAGEnriched != nil {
		req.OnRAGEnriched(enrichedQuery)
	}
	orMessages := l.BuildMessages(ctx, contextData, req.HistoryContent, req.CurrentMessageParts, enrichedQuery)

	// Extract image FileParts from current message for tools that operate
	// on attached photos (generate_image without explicit artifact IDs).
	currentMessageImages := extractImageFileParts(req.CurrentMessageParts)
	tcc := ToolCallContext{
		UserID:                  req.UserID,
		CurrentMessageImages:    currentMessageImages,
		TrustedArtifactIDs:      trustedArtifactIDs(req, contextData),
		ArtifactDeliveryEnabled: req.RichOutput,
		ChatModel:               chat.Model,
	}
	requestTools := l.toolsForRequest(req.RichOutput)

	// Prepare plugins
	var plugins []llm.Plugin
	if l.cfg.LLM.PDFParserEngine != "" {
		plugins = append(plugins, llm.Plugin{
			ID: "file-parser",
			PDF: llm.PDFConfig{
				Engine: l.cfg.LLM.PDFParserEngine,
			},
		})
	}

	// Build reasoning config once — constant across tool iterations.
	// Explicit reasoning.effort prevents Gemini 3.1 Pro from leaking internal
	// chain-of-thought into message.content (see docs/bugs/2026-04-22-laplace-thought-leak/).
	// "auto" omits the field, letting Gemini pick its own thinking budget.
	reasoning := llm.ReasoningFor(chat.ThinkingLevel)

	// Tool loop
	tracker := agentlog.NewTurnTracker()
	var finalResponse string
	var generatedArtifactIDs []int64
	var generatedArtifacts []artifactdelivery.Generated
	var selectedArtifacts []artifactdelivery.Selected
	// seenURLs collects every source URL returned by search tools this turn,
	// so the citation guard can strip links the model invented or altered.
	seenURLs := make(map[string]bool)
	emptyRetries := 0

	var totalLLMDuration time.Duration
	var totalToolDuration time.Duration
	var firstContentDelay time.Duration

	maxToolIterations := l.cfg.Agents.GetChatMaxToolIterations()
	// synthesisTurn flips once the tool budget is spent: the model gets one
	// final turn with no tools and an explicit instruction to answer from what
	// it has gathered. Before this existed the loop broke on a tool-call turn
	// and the user got the localized empty-response placeholder — all the
	// tool-result tokens were paid for and then thrown away.
	synthesisTurn := false
	// rejectedTools names the tools whose last call was refused with
	// instructions (ToolResult.Rejected). A refusal on the last budgeted round
	// would otherwise lose the write for good, so it earns one extra round
	// offering only those tools.
	var rejectedTools []string
	repairGranted := false

	for {
		// toolIterationsFinal is the span-captured counter declared at the
		// top of Execute — using it directly means the final value already
		// lives where the deferred closure can read it.
		turnTools := requestTools
		budgetSpent := toolIterationsFinal >= maxToolIterations && !synthesisTurn
		if repairTools := toolsNamed(requestTools, rejectedTools); budgetSpent && !repairGranted && len(repairTools) > 0 {
			repairGranted = true
			budgetSpent = false
			turnTools = repairTools
			logger.Info("tool budget spent on a rejected call, allowing one repair round", "tools", rejectedTools)
			span.SetAttributes(attribute.Bool("laplace.repair_round", true))
		}
		if budgetSpent {
			synthesisTurn = true
			logger.Warn("max tool iterations reached, forcing synthesis turn", "iterations", toolIterationsFinal)
			span.SetAttributes(attribute.Bool("laplace.synthesis_turn", true))
			orMessages = append(orMessages, llm.Message{
				Role:    "system",
				Content: l.translator.Get(l.cfg.Bot.Language, "bot.tool_budget_synthesis"),
			})
		}
		toolIterationsFinal++

		contextData.TokenEstimates.FinalTotal = llm.EstimateMessagesTokens(orMessages)
		orReq := llm.ChatCompletionRequest{
			Model:     chat.Model,
			Messages:  orMessages,
			Plugins:   plugins,
			Tools:     turnTools,
			Reasoning: reasoning,
			UserID:    string(req.UserID),
		}
		if synthesisTurn {
			// No tools, and the tool rounds rewritten as plain dialogue. With
			// native tool_calls / tool messages in the history, Gemini keeps
			// calling tools whether the request withholds them or sets
			// tool_choice "none" (replayed on a captured synthesis turn: 0/8
			// text answers either way, 8/8 once flattened). Only this
			// request is flattened; orMessages keeps the native history.
			orReq.Tools = nil
			orReq.Messages = l.flattenToolRounds(orMessages)
		}

		tracker.StartTurn()
		llmStart := time.Now()

		// Adapter: streaming and buffered paths produce a uniform
		// `turnOutcome` so the rest of the loop body is path-agnostic.
		outcome, err := l.runChatTurn(ctx, orReq, req, logger)
		llmDuration := time.Since(llmStart)
		totalLLMDuration += llmDuration

		if err != nil {
			logger.Error("failed to get LLM completion", "error", err)
			// Fatal, but tool iterations may already have produced (and paid
			// for) generated images. Return them in a partial Response so the
			// bot layer can still deliver them; err stays non-nil, so callers
			// must not treat this as a normal reply.
			promptTokens, completionTokens := tracker.TotalTokens()
			resp = &Response{
				GeneratedArtifactIDs: generatedArtifactIDs,
				GeneratedArtifacts:   generatedArtifacts,
				SelectedArtifacts:    selectedArtifacts,
				PromptTokens:         promptTokens,
				CompletionTokens:     completionTokens,
				TotalCost:            tracker.TotalCost(),
				LLMDuration:          totalLLMDuration,
				ToolDuration:         totalToolDuration,
				TotalTurns:           tracker.TurnCount(),
				RAGInfo:              contextData.RAGInfo,
				Messages:             orMessages,
				ConversationTurns:    tracker.Build(),
				TokenEstimates:       contextData.TokenEstimates,
			}
			return resp, fmt.Errorf("LLM call failed: %w", err)
		}

		// Capture TTFT from the first iteration that produced content (stream mode only).
		if firstContentDelay == 0 && outcome.firstContentDelay > 0 {
			firstContentDelay = outcome.firstContentDelay
		}

		tracker.EndTurn(
			outcome.debugRequestBody,
			outcome.debugResponseBody,
			outcome.promptTokens,
			outcome.completionTokens,
			outcome.cost,
		)

		// Check for empty response - retry. A tool call normally means the
		// turn wasn't empty, but on the synthesis turn tool calls are
		// forbidden, so a hallucinated call with no content is just another
		// empty response worth retrying.
		if strings.TrimSpace(outcome.content) == "" && (len(outcome.toolCalls) == 0 || synthesisTurn) {
			logger.Warn("empty LLM response (no content, no tools)",
				"finish_reason", outcome.finishReason,
				"model", outcome.model,
				"retry_attempt", emptyRetries+1,
			)

			if emptyRetries < maxEmptyRetries {
				emptyRetries++

				// Cache-busting: add nonce to system message to bypass poisoned cache
				// This forces OpenRouter/Google to recompute instead of replaying cached failure
				nonce := fmt.Sprintf("\n\n[retry-bust-%d]", time.Now().UnixNano())
				if len(orMessages) > 0 && orMessages[0].Role == "system" {
					if contentSlice, ok := orMessages[0].Content.([]interface{}); ok {
						contentSlice = append(contentSlice,
							llm.TextPart{Type: "text", Text: nonce})
						orMessages[0].Content = contentSlice
					}
				}

				logger.Info("retrying after empty response with cache buster", "attempt", emptyRetries)
				continue
			}

			// Build partial response with error for debugging
			promptTokens, completionTokens := tracker.TotalTokens()
			return &Response{
				Content:              "", // Empty due to error
				Error:                errors.New("max empty response retries reached"),
				GeneratedArtifactIDs: generatedArtifactIDs,
				GeneratedArtifacts:   generatedArtifacts,
				SelectedArtifacts:    selectedArtifacts,
				PromptTokens:         promptTokens,
				CompletionTokens:     completionTokens,
				TotalCost:            tracker.TotalCost(),
				LLMDuration:          totalLLMDuration,
				ToolDuration:         totalToolDuration,
				TotalTurns:           tracker.TurnCount(),
				FirstContentDelay:    firstContentDelay,
				RAGInfo:              contextData.RAGInfo,
				Messages:             orMessages,
				ConversationTurns:    tracker.Build(),
				TokenEstimates:       contextData.TokenEstimates,
				WasEmpty:             true, // retries exhausted — orchestrator surfaces bot.anomaly.empty_response
			}, nil
		}

		// Reset retry counter on successful response
		if emptyRetries > 0 {
			logger.Info("retry successful after empty response", "attempts", emptyRetries)
			emptyRetries = 0
		}

		// Handle tool calls. On the synthesis turn no tools were offered, so
		// any tool call in the outcome is a hallucination — fall through and
		// take whatever content came with it as the final answer.
		if len(outcome.toolCalls) > 0 && !synthesisTurn {
			logger.Info("Model requested tool calls", "count", len(outcome.toolCalls))

			// Send intermediate message if present.
			// In stream mode the buffered content was NOT forwarded to
			// OnContentDelta (forwarding halts on the first tool-call delta);
			// surface it here as a separate message so the user-visible
			// behavior matches the buffered path.
			if outcome.content != "" && strings.TrimSpace(outcome.content) != "" {
				if req.OnIntermediateMessage != nil {
					req.OnIntermediateMessage(outcome.content)
				}
			}

			// Add assistant message with tool calls
			var content interface{} = outcome.content
			if outcome.content == "" {
				content = nil
			}
			orMessages = append(orMessages, llm.Message{
				Role:             "assistant",
				Content:          content,
				ToolCalls:        outcome.toolCalls,
				ReasoningDetails: outcome.reasoningDetails,
			})

			// Execute tools — stamp the iteration so the tool span carries
			// "this dispatch belongs to laplace turn N", queryable as
			// {span.tool.iteration=2} in TraceQL.
			tcc.Iteration = toolIterationsFinal
			toolStart := time.Now()
			previewOrdinalBase := countGeneratedPreviews(generatedArtifacts)
			toolMessages, toolArtifactIDs, toolGenerated, toolSelected, toolCitations, toolRejected := l.executeToolCalls(
				ctx, toolHandler, tcc, outcome.toolCalls,
				previewOrdinalBase, req.RichOutput,
				req.OnToolStart, logger,
			)
			totalToolDuration += time.Since(toolStart)
			rejectedTools = toolRejected

			generatedArtifactIDs = append(generatedArtifactIDs, toolArtifactIDs...)
			generatedArtifacts = append(generatedArtifacts, toolGenerated...)
			selectedArtifacts = append(selectedArtifacts, toolSelected...)
			// A later tool-loop iteration may edit a just-generated image by the
			// internal ID returned in its tool result. Keep those IDs out of the
			// stored-artifact delivery allowlist: their presentation was already
			// fixed by generate_image.delivery_mode.
			tcc.GeneratedInputArtifactIDs = appendUniqueArtifactIDs(tcc.GeneratedInputArtifactIDs, toolArtifactIDs...)
			for _, c := range toolCitations {
				seenURLs[c.URL] = true
			}
			orMessages = append(orMessages, toolMessages...)
			continue
		}

		// Final response
		finalResponse = outcome.content
		break
	}

	// Sanitize response
	originalContent := finalResponse
	finalResponse, wasSanitized := SanitizeLLMResponse(finalResponse)
	if wasSanitized {
		logger.Warn("sanitized LLM response (removed hallucination artifacts)")
	}

	// Ground source links: unwrap any link whose URL wasn't returned by a
	// search tool this turn (model invented or altered it). Keeps the text.
	finalResponse, strippedURLs := stripUnverifiedLinks(finalResponse, seenURLs)
	if len(strippedURLs) > 0 {
		logger.Warn("stripped unverified source links", "count", len(strippedURLs))
	}

	// Handle empty final response
	wasEmpty := strings.TrimSpace(finalResponse) == ""
	if wasEmpty {
		finalResponse = l.translator.Get(l.cfg.Bot.Language, "bot.empty_response")
	}

	promptTokens, completionTokens := tracker.TotalTokens()

	resp = &Response{
		Content:              finalResponse,
		GeneratedArtifactIDs: generatedArtifactIDs,
		GeneratedArtifacts:   generatedArtifacts,
		SelectedArtifacts:    selectedArtifacts,
		PromptTokens:         promptTokens,
		CompletionTokens:     completionTokens,
		TotalCost:            tracker.TotalCost(),
		LLMDuration:          totalLLMDuration,
		ToolDuration:         totalToolDuration,
		TotalTurns:           tracker.TurnCount(),
		FirstContentDelay:    firstContentDelay,
		RAGInfo:              contextData.RAGInfo,
		Messages:             orMessages,
		ConversationTurns:    tracker.Build(),
		WasEmpty:             wasEmpty,
		WasSanitized:         wasSanitized,
		StrippedURLs:         strippedURLs,
		TokenEstimates:       contextData.TokenEstimates,
	}
	if wasSanitized {
		resp.OriginalContent = originalContent
	}
	return resp, nil
}

// turnOutcome is the unified shape produced by both the buffered
// CreateChatCompletion path and the SSE streaming path. It carries just the
// fields the tool loop in Execute reads after each iteration.
type turnOutcome struct {
	content           string
	toolCalls         []llm.ToolCall
	reasoningDetails  interface{}
	finishReason      string
	model             string
	promptTokens      int
	completionTokens  int
	cost              *float64
	debugRequestBody  string
	debugResponseBody string
	firstContentDelay time.Duration // set only when stream mode forwarded content
}

// runChatTurn dispatches one LLM turn through either the buffered or
// streaming LLM API based on req.UseStreaming.
func (l *Laplace) runChatTurn(
	ctx context.Context,
	orReq llm.ChatCompletionRequest,
	req *Request,
	logger *slog.Logger,
) (*turnOutcome, error) {
	ctx = agent.WithAgentType(ctx, agent.TypeLaplace)
	if req.UseStreaming {
		stream, err := l.runStreamingTurn(ctx, orReq, req.OnContentDelta, logger)
		if err != nil {
			return nil, err
		}
		return &turnOutcome{
			content:           stream.Content,
			toolCalls:         stream.ToolCalls,
			reasoningDetails:  stream.ReasoningDetails,
			finishReason:      stream.FinishReason,
			model:             stream.Model,
			promptTokens:      stream.PromptTokens,
			completionTokens:  stream.CompletionTokens,
			cost:              stream.Cost,
			debugRequestBody:  stream.DebugRequestBody,
			debugResponseBody: stream.DebugResponseBody,
			firstContentDelay: stream.FirstContentDelay,
		}, nil
	}

	resp, err := l.orClient.CreateChatCompletion(ctx, orReq)
	if err != nil {
		return nil, err
	}
	if len(resp.Choices) == 0 {
		return nil, errors.New("empty response from LLM")
	}
	choice := resp.Choices[0]
	return &turnOutcome{
		content:           choice.Message.Content,
		toolCalls:         choice.Message.ToolCalls,
		reasoningDetails:  choice.Message.ReasoningDetails,
		finishReason:      choice.FinishReason,
		model:             resp.Model,
		promptTokens:      resp.Usage.PromptTokens,
		completionTokens:  resp.Usage.CompletionTokens,
		cost:              resp.Usage.Cost,
		debugRequestBody:  resp.DebugRequestBody,
		debugResponseBody: resp.DebugResponseBody,
	}, nil
}

// executeToolCalls executes tool calls and returns model-facing messages plus
// ordered, transport-neutral artifact-delivery side channels. onToolStart
// receives the tool name and raw arguments JSON so the bot wiring can show a
// localized status with the tool's primary argument (e.g. a search query).
func (l *Laplace) executeToolCalls(
	ctx context.Context,
	handler ToolHandler,
	tcc ToolCallContext,
	toolCalls []llm.ToolCall,
	generatedOrdinalBase int,
	advertiseMediaLayout bool,
	onToolStart func(toolName, arguments string),
	logger *slog.Logger,
) ([]llm.Message, []int64, []artifactdelivery.Generated, []artifactdelivery.Selected, []llm.Citation, []string) {
	n := len(toolCalls)
	if n == 0 {
		return nil, nil, nil, nil, nil, nil
	}

	// Each tool call's outcome is stored by its declared index so the assembled
	// result preserves order regardless of execution order.
	type execResult struct {
		toolName           string
		msg                llm.Message
		artifactIDs        []int64
		generatedArtifacts []artifactdelivery.Generated
		selectedArtifacts  []artifactdelivery.Selected
		citations          []llm.Citation
		rejected           bool
	}
	results := make([]execResult, n)

	run := func(i int, tc llm.ToolCall) {
		result, err := handler.ExecuteToolCall(ctx, tcc, tc.Function.Name, tc.Function.Arguments)
		if err != nil {
			logger.Error("tool execution failed", "error", err, "tool", tc.Function.Name)
			results[i] = execResult{
				toolName: tc.Function.Name,
				msg: llm.Message{
					Role:       "tool",
					Content:    fmt.Sprintf("Tool execution failed: %v", err),
					ToolCallID: tc.ID,
				},
			}
			return
		}
		artifactIDs, generated := normalizeGeneratedDelivery(result)
		results[i] = execResult{
			toolName:           tc.Function.Name,
			msg:                llm.Message{Role: "tool", Content: result.Content, ToolCallID: tc.ID},
			artifactIDs:        artifactIDs,
			generatedArtifacts: generated,
			selectedArtifacts:  append([]artifactdelivery.Selected(nil), result.SelectedArtifacts...),
			citations:          result.Citations,
			rejected:           result.Rejected,
		}
	}

	// generate_image calls are independent (each writes its own file + artifact
	// row) and slow (minutes each), so a multi-image turn runs them concurrently,
	// bounded by max_concurrent. Every other tool may mutate shared state
	// (memory/people) and runs inline in declared order. onToolStart fires up
	// front for each call so the UI reflects every dispatched tool.
	// generate_video jobs are likewise independent and take a minute or more,
	// with their own (smaller) concurrency cap.
	var wg sync.WaitGroup
	imageConcurrency, videoConcurrency := 4, 2
	if l.cfg != nil {
		imageConcurrency = l.cfg.Agents.ImageGenerator.GetMaxConcurrent()
		videoConcurrency = l.cfg.Agents.VideoGenerator.GetMaxConcurrent()
	}
	sems := map[string]chan struct{}{
		"generate_image": make(chan struct{}, imageConcurrency),
		"generate_video": make(chan struct{}, videoConcurrency),
	}

	for i, tc := range toolCalls {
		if onToolStart != nil {
			onToolStart(tc.Function.Name, tc.Function.Arguments)
		}
		if sem, parallel := sems[tc.Function.Name]; parallel {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, tc llm.ToolCall, sem chan struct{}) {
				defer wg.Done()
				defer func() { <-sem }()
				run(i, tc)
			}(i, tc, sem)
			continue
		}
		run(i, tc)
	}
	wg.Wait()

	// Generated-media ordinals are assigned only after every parallel call has
	// joined. The stable order is therefore tool-loop iteration, declared
	// tool_calls index, then provider output order inside one call; completion
	// timing can never swap MEDIA references. Only modes which contain a preview
	// receive an ordinal: original-only files cannot be embedded in rich prose.
	// The base is therefore the number of previews produced by earlier tool-loop
	// iterations, not the total number of generated artifacts.
	batchPreviews := 0
	for i := range results {
		if results[i].toolName != "generate_image" {
			continue
		}
		batchPreviews += countGeneratedPreviews(results[i].generatedArtifacts)
	}
	if generatedOrdinalBase < 0 {
		generatedOrdinalBase = 0
	}
	nextGeneratedOrdinal := generatedOrdinalBase + 1
	if advertiseMediaLayout {
		for i := range results {
			if results[i].toolName != "generate_image" {
				continue
			}
			previewCount := countGeneratedPreviews(results[i].generatedArtifacts)
			if previewCount == 0 {
				continue
			}
			results[i].msg.Content = appendGeneratedMediaPlacementGuidance(
				fmt.Sprint(results[i].msg.Content),
				nextGeneratedOrdinal,
				previewCount,
			)
			nextGeneratedOrdinal += previewCount
		}
		cumulativeGenerated := generatedOrdinalBase + batchPreviews
		// Once the turn crosses the directed-layout bound, keep the override as
		// the final instruction in every later tool batch. Otherwise a search or
		// memory result after image generation could make the earlier warning
		// non-terminal and tempt the model to emit MEDIA:11 anyway.
		if cumulativeGenerated > maxGeneratedMediaLayoutRefs && len(results) > 0 {
			last := len(results) - 1
			results[last].msg.Content = appendGeneratedMediaLayoutDisabled(
				fmt.Sprint(results[last].msg.Content),
				cumulativeGenerated,
			)
		}
	}

	toolMessages := make([]llm.Message, 0, n)
	var artifactIDs []int64
	var generatedArtifacts []artifactdelivery.Generated
	var selectedArtifacts []artifactdelivery.Selected
	var citations []llm.Citation
	var rejected []string
	for i := range results {
		toolMessages = append(toolMessages, results[i].msg)
		artifactIDs = append(artifactIDs, results[i].artifactIDs...)
		generatedArtifacts = append(generatedArtifacts, results[i].generatedArtifacts...)
		selectedArtifacts = append(selectedArtifacts, results[i].selectedArtifacts...)
		citations = append(citations, results[i].citations...)
		if results[i].rejected {
			rejected = append(rejected, results[i].toolName)
		}
	}
	return toolMessages, artifactIDs, generatedArtifacts, selectedArtifacts, citations, rejected
}

// toolsNamed returns the tools whose function name is in names.
func toolsNamed(all []llm.Tool, names []string) []llm.Tool {
	var out []llm.Tool
	for _, t := range all {
		if slices.Contains(names, t.Function.Name) {
			out = append(out, t)
		}
	}
	return out
}

// normalizeGeneratedDelivery bridges old tool handlers that return only raw
// IDs and the typed delivery contract. Typed entries are canonical when
// present; legacy IDs default to preview, matching pre-V2 behavior without
// making resolution (2K/4K) imply an original file.
func normalizeGeneratedDelivery(result *ToolResult) ([]int64, []artifactdelivery.Generated) {
	if result == nil {
		return nil, nil
	}
	if len(result.GeneratedArtifacts) == 0 {
		ids := append([]int64(nil), result.GeneratedArtifactIDs...)
		generated := make([]artifactdelivery.Generated, 0, len(ids))
		for _, id := range ids {
			generated = append(generated, artifactdelivery.Generated{
				ArtifactID: id,
				Mode:       artifactdelivery.ModePreview,
			})
		}
		return ids, generated
	}

	generated := append([]artifactdelivery.Generated(nil), result.GeneratedArtifacts...)
	ids := make([]int64, 0, len(generated))
	for i := range generated {
		if generated[i].Mode == "" {
			generated[i].Mode = artifactdelivery.ModePreview
		}
		ids = append(ids, generated[i].ArtifactID)
	}
	return ids, generated
}

// countGeneratedPreviews counts photo previews, the only outputs that take a
// MEDIA:n ordinal. Generated videos are delivered after the reply instead.
func countGeneratedPreviews(generated []artifactdelivery.Generated) int {
	count := 0
	for _, item := range generated {
		if item.Video {
			continue
		}
		if item.Mode == artifactdelivery.ModePreview || item.Mode == artifactdelivery.ModePreviewAndOriginal {
			count++
		}
	}
	return count
}

func appendGeneratedMediaPlacementGuidance(content string, firstOrdinal, count int) string {
	refs := make([]string, 0, count)
	for ordinal := firstOrdinal; ordinal < firstOrdinal+count; ordinal++ {
		refs = append(refs, fmt.Sprintf("MEDIA:%d", ordinal))
	}
	guidance := fmt.Sprintf(
		"Turn-local delivery placement references for this call, in output order: %s. "+
			"Use them only with the standalone ###MEDIA:...### grammar in <output_format>, and only in the final user-facing reply after all tool calls. "+
			"Artifact IDs are only for input_artifact_ids in later generate_image tool calls; MEDIA references are only for delivery layout. "+
			"Do not mention artifact IDs, MEDIA references, or this layout protocol in visible prose.",
		strings.Join(refs, ", "),
	)
	if strings.TrimSpace(content) == "" {
		return guidance
	}
	return strings.TrimSpace(content) + "\n\n" + guidance
}

func appendGeneratedMediaLayoutDisabled(content string, cumulativeGenerated int) string {
	guidance := fmt.Sprintf(
		"There are now %d generated images queued in this turn, above the %d-image MEDIA layout limit. "+
			"In the final user-facing reply, omit every ###MEDIA:...### directive; the app will deliver all images automatically in generation order. "+
			"Do not mention this layout limitation or any internal references to the user.",
		cumulativeGenerated,
		maxGeneratedMediaLayoutRefs,
	)
	if strings.TrimSpace(content) == "" {
		return guidance
	}
	return strings.TrimSpace(content) + "\n\n" + guidance
}

// recordMediaParts emits a laplace.media_parts span event listing every
// piece of multimodal input the agent will see this turn — both attachments
// from the current user message and artifacts the reranker pulled from
// storage. The body is hash-addressed metadata only; replay matches each
// entry to artifact storage by sha256 to reconstruct the original FilePart.
//
// Always emit (even when empty) so absence in the trace is meaningful — it
// means the user's turn truly had no media, not that we forgot to record.
func (l *Laplace) recordMediaParts(ctx context.Context, req *Request, contextData *ContextData) {
	span := trace.SpanFromContext(ctx)
	parts := make([]agent.MediaPartWithSource, 0, len(req.CurrentMessageParts)+len(contextData.SelectedArtifactIDs))
	for _, p := range req.CurrentMessageParts {
		if _, ok := p.(llm.FilePart); ok {
			parts = append(parts, agent.MediaPartWithSource{Part: p, Source: "current_message"})
		}
	}
	// Reranker-selected artifact bytes are loaded later in BuildMessages —
	// at this point we only know the IDs. Emit minimal entries (no hash) so
	// replay sees the count + source; the per-artifact loaded event below
	// fills in mime/size/sha once the file is read off disk.
	span.SetAttributes(
		attribute.Int("laplace.media.current_message", len(parts)),
		attribute.Int("laplace.media.reranker_selected", len(contextData.SelectedArtifactIDs)),
	)
	if len(parts) == 0 {
		return
	}
	if body := agent.FormatMediaPartsWithSources(parts); body != "" {
		obs.RecordContent(span, "laplace.media_parts", body)
	}
}

// extractImageFileParts walks the current-message multimodal parts and
// collects FilePart entries whose file_data is an image MIME. These are
// used by tools that edit/combine attached photos without the LLM having
// to cite artifact IDs.
func extractImageFileParts(parts []interface{}) []llm.FilePart {
	var images []llm.FilePart
	for _, p := range parts {
		fp, ok := p.(llm.FilePart)
		if !ok {
			continue
		}
		if strings.HasPrefix(fp.File.FileData, "data:image/") {
			images = append(images, fp)
		}
	}
	return images
}

// LogExecution logs the execution to agent logger.
func (l *Laplace) LogExecution(ctx context.Context, userID storage.ScopeID, resp *Response, cost float64) {
	if l.agentLogger == nil {
		return
	}

	fullPrompt := formatMessagesForLog(resp.Messages)

	var resultsJSON []byte
	if resp.RAGInfo != nil && len(resp.RAGInfo.Results) > 0 {
		resultsJSON, _ = json.Marshal(resp.RAGInfo.Results)
	}

	metadata := map[string]interface{}{}
	if resp.RAGInfo != nil {
		metadata["original_query"] = resp.RAGInfo.OriginalQuery
		metadata["enriched_query"] = resp.RAGInfo.EnrichedQuery
		metadata["retrieval_results"] = string(resultsJSON)
	}

	var firstRequest, lastResponse interface{}
	if resp.ConversationTurns != nil && len(resp.ConversationTurns.Turns) > 0 {
		firstRequest = resp.ConversationTurns.Turns[0].Request
		lastTurn := resp.ConversationTurns.Turns[len(resp.ConversationTurns.Turns)-1]
		lastResponse = lastTurn.Response
	}

	// Build log entry
	entry := agentlog.Entry{
		UserID:            userID,
		AgentType:         agentlog.AgentLaplace,
		InputPrompt:       fullPrompt,
		InputContext:      firstRequest,
		OutputResponse:    resp.Content,
		OutputContext:     lastResponse,
		Model:             l.loggedModel(resp),
		PromptTokens:      resp.PromptTokens,
		CompletionTokens:  resp.CompletionTokens,
		TotalCost:         &cost,
		DurationMs:        int(resp.LLMDuration.Milliseconds()),
		ConversationTurns: resp.ConversationTurns,
		Metadata:          metadata,
		Success:           resp.Error == nil,
	}

	if resp.Error != nil {
		entry.ErrorMessage = resp.Error.Error()
	}

	l.agentLogger.Log(ctx, entry)
}

// formatMessagesForLog formats LLM messages into a human-readable string.
func formatMessagesForLog(messages []llm.Message) string {
	var sb strings.Builder
	for i, msg := range messages {
		if i > 0 {
			sb.WriteString("\n\n")
		}
		role := strings.ToUpper(msg.Role)
		fmt.Fprintf(&sb, "=== %s ===\n", role)

		switch content := msg.Content.(type) {
		case string:
			sb.WriteString(content)
		case []interface{}:
			for _, part := range content {
				if tp, ok := part.(llm.TextPart); ok {
					sb.WriteString(tp.Text)
				} else if m, ok := part.(map[string]interface{}); ok {
					if t, ok := m["type"].(string); ok && t == "text" {
						if text, ok := m["text"].(string); ok {
							sb.WriteString(text)
						}
					} else if t == "image_url" {
						sb.WriteString("[IMAGE]")
					} else if t == "input_audio" {
						sb.WriteString("[AUDIO]")
					}
				}
			}
		}

		if len(msg.ToolCalls) > 0 {
			sb.WriteString("\n\n[TOOL CALLS]")
			for _, tc := range msg.ToolCalls {
				fmt.Fprintf(&sb, "\n- %s(%s)", tc.Function.Name, tc.Function.Arguments)
			}
		}
	}
	return sb.String()
}

// Hallucination sanitization

// HallucinationTags contains known hallucination markers that should be removed from LLM output.
var HallucinationTags = []string{
	"</tool_code>",
	"</tool_call>",
	"</s>",
	"<|endoftext|>",
	"<|end|>",
	"default_api:",
}

var consecutiveJSONBlocksPattern = regexp.MustCompile("(?s)(```json\\s*\\{[^`]*\\}\\s*```\\s*){3,}")
var defaultAPIPattern = regexp.MustCompile(`default_api:\w+\{`)

// thoughtTagPattern matches leading thought-tag wrappers that Gemini 3.x
// occasionally emits into content instead of the reasoning field.
// Covers: `![thought ... ]`, `[thought ... ]`, `<thought>...</thought>`,
// `[light_thought ... ]`, `![light_thought ... ]`.
// Only matches when there's a clear closing bracket/tag — conservative.
var thoughtTagPattern = regexp.MustCompile(
	`(?s)\A\s*(?:!?\s*\[\s*(?:thought|light_thought)\b.*?\]|<thought>.*?</thought>)\s*`,
)

// thoughtProseSentinels are phrases that mark the end of a leaked reasoning
// block when the model emits pure English chain-of-thought without any tag
// wrapper. Each sentinel is specific enough not to collide with legitimate
// Russian answers. See docs/bugs/2026-04-22-laplace-thought-leak/.
//
// Processed in order — first match wins. "Before" behaviour strips the sentinel
// and everything that precedes it. "After" behaviour keeps the sentinel as part
// of the answer (used when the sentinel is the model's own apology line).
var thoughtProseSentinels = []struct {
	marker string
	// if true, the marker itself is the start of the real answer (keep it);
	// if false, the marker ends the reasoning (drop everything up to and
	// including it).
	keepMarker bool
}{
	// Russian apology-start is checked first — it unambiguously marks the real
	// answer even when preceding (Done) loop noise is present.
	{"Системный тайм-аут вызвал дублирование", true},
	{"Thinking Process End.\n\n", false},
	{"Proceeding to generate.\n", false},
	{"End of thought process.\n", false},
	{"(Done)\n(Done)\n(Done)", false},
}

// latinRatioThreshold is the minimum ratio of Latin to (Latin + Cyrillic)
// letters in the first ~200 letters that makes the prose-sentinel tier
// consider stripping. Counting only letters (not punctuation or digits)
// keeps the gate stable regardless of how punctuation-heavy the prose is.
const latinRatioThreshold = 0.9

// isLeadingLatinProse reports whether the first ~100 letters of text are
// overwhelmingly Latin — the signature of a leaked English chain-of-thought
// block preceding a real (usually Russian) answer. A handful of Cyrillic
// characters (quoted draft phrases, proper nouns) won't trip the gate.
// The window is deliberately small so a sentinel boundary close to the
// start of content doesn't drag the ratio down with Russian that follows it.
func isLeadingLatinProse(text string) bool {
	const sampleLetters = 100
	latin, cyrillic := 0, 0
	for _, r := range text {
		switch {
		case (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z'):
			latin++
		case (r >= 'А' && r <= 'я') || r == 'Ё' || r == 'ё':
			cyrillic++
		}
		if latin+cyrillic >= sampleLetters {
			break
		}
	}
	total := latin + cyrillic
	if total < 40 {
		// Too short to judge; don't fire tier B.
		return false
	}
	return float64(latin)/float64(total) >= latinRatioThreshold
}

// SanitizeLLMResponse removes hallucination artifacts from LLM response.
// Returns the sanitized text and a boolean indicating if sanitization occurred.
// An empty result is a legitimate outcome — the caller substitutes the
// localized bot.empty_response string when this function returns "".
func SanitizeLLMResponse(text string) (string, bool) {
	sanitized := false

	// Remove Gemini's "default_api:" hallucinated tool calls
	if loc := defaultAPIPattern.FindStringIndex(text); loc != nil {
		startIdx := loc[1] - 1
		endIdx := FindMatchingBrace(text, startIdx)
		if endIdx != -1 {
			before := strings.TrimSpace(text[:loc[0]])
			after := strings.TrimSpace(text[endIdx+1:])
			switch {
			case before != "" && after != "":
				text = before + "\n\n" + after
			case after != "":
				text = after
			default:
				text = before
			}
			sanitized = true
		}
	}

	// Truncate on other hallucination tags
	for _, tag := range HallucinationTags {
		if tag == "default_api:" {
			continue
		}
		if idx := strings.Index(text, tag); idx != -1 {
			text = strings.TrimSpace(text[:idx])
			sanitized = true
		}
	}

	// Truncate on 3+ consecutive JSON blocks
	if loc := consecutiveJSONBlocksPattern.FindStringIndex(text); loc != nil {
		text = strings.TrimSpace(text[:loc[0]])
		sanitized = true
	}

	// Tier A: strip leading thought-tag wrapper (Gemini 3.x reasoning leak).
	if loc := thoughtTagPattern.FindStringIndex(text); len(loc) == 2 && loc[0] == 0 {
		text = strings.TrimSpace(text[loc[1]:])
		sanitized = true
	}

	// Tier B: untagged reasoning leak — content begins with English prose
	// and contains one of a small set of known sentinel phrases. Only
	// fires when leading content is Latin-dominant; avoids false
	// positives on legitimate Russian responses that happen to quote
	// English.
	if isLeadingLatinProse(text) {
		for _, s := range thoughtProseSentinels {
			idx := strings.Index(text, s.marker)
			if idx < 0 {
				continue
			}
			if s.keepMarker {
				text = text[idx:]
			} else {
				text = text[idx+len(s.marker):]
			}
			text = strings.TrimSpace(text)
			sanitized = true
			break
		}
	}

	return text, sanitized
}

// FindMatchingBrace finds the index of the closing brace matching the opening brace at startIdx.
// Returns -1 if no matching brace is found.
func FindMatchingBrace(text string, startIdx int) int {
	if startIdx >= len(text) || text[startIdx] != '{' {
		return -1
	}

	depth := 0
	inString := false
	escaped := false

	for i := startIdx; i < len(text); i++ {
		c := text[i]

		if escaped {
			escaped = false
			continue
		}

		if c == '\\' && inString {
			escaped = true
			continue
		}

		if c == '"' {
			inString = !inString
			continue
		}

		if inString {
			continue
		}

		switch c {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return i
			}
		}
	}

	return -1
}
