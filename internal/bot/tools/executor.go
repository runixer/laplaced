package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/runixer/laplaced/internal/agentlog"
	"github.com/runixer/laplaced/internal/artifactdelivery"
	"github.com/runixer/laplaced/internal/calc"
	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/fetch"
	"github.com/runixer/laplaced/internal/files"
	"github.com/runixer/laplaced/internal/i18n"
	"github.com/runixer/laplaced/internal/llm"
	"github.com/runixer/laplaced/internal/obs"
	"github.com/runixer/laplaced/internal/projects"
	"github.com/runixer/laplaced/internal/rag"
	"github.com/runixer/laplaced/internal/storage"
)

// CallContext carries execution context needed by individual tool handlers.
// Some tools (generate_image) need the user's current-message image parts;
// all tools need UserID for data isolation.
type CallContext struct {
	UserID storage.ScopeID
	// CurrentMessageImages is the image FileParts attached to the current
	// user message. generate_image uses these as default input when the LLM
	// does not pass explicit artifact IDs.
	CurrentMessageImages []llm.FilePart
	// Iteration is the 1-based laplace tool-loop iteration. Recorded on the
	// tool_executor span as tool.iteration; zero is acceptable for callers
	// outside the laplace loop (none today).
	Iteration int
	// ArtifactDeliveryEnabled is set only for private Telegram rich-send turns.
	// send_artifacts fails closed when it is false, even if a model hallucinates
	// the function name outside the advertised tool set.
	ArtifactDeliveryEnabled bool
	// TrustedArtifactIDs is the bounded, application-authored inventory exposed
	// to this exact turn. User text cannot add IDs to it.
	TrustedArtifactIDs []int64
	// GeneratedInputArtifactIDs contains images produced by confirmed earlier
	// tool-loop iterations. generate_image may consume them for same-turn edits;
	// send_artifacts must not use them to override the declared delivery mode.
	GeneratedInputArtifactIDs []int64
	// ChatModel is the sender's resolved chat model (user overrides applied).
	// watch_video watches with it unless agents.video_watcher.model is set.
	ChatModel string
	// Calc is the calculate session of this reply: variables computed by one
	// calculate call stay available to the next, and the per-reply call
	// budget is counted here. Nil means a fresh single-use session.
	Calc *calc.Session
}

// Result is the richer return type of tool execution. Content is what gets
// fed back to the LLM; GeneratedArtifactIDs are artifact IDs produced
// during the call (e.g. by generate_image) for the orchestrator to surface
// in the final user reply.
type Result struct {
	Content              string
	GeneratedArtifactIDs []int64
	GeneratedArtifacts   []artifactdelivery.Generated
	SelectedArtifacts    []artifactdelivery.Selected
	// Citations are source URLs returned by web-search tools (perplexity/sonar).
	// The orchestrator uses them to verify links in the final reply (strip any
	// link whose URL isn't in this set). Nil for non-search tools.
	Citations []llm.Citation
	// Rejected marks a call that was refused with instructions the model can
	// act on, as opposed to a failure. The tool loop uses it to allow one
	// corrected attempt even when the tool budget is spent.
	Rejected bool
}

// ToolExecutor handles tool execution for the bot.
// It dispatches tool calls to appropriate handlers and manages
// access to repositories and services.
type ToolExecutor struct {
	orClient        llm.Client
	factRepo        storage.FactRepository
	factHistoryRepo storage.FactHistoryRepository
	peopleRepo      storage.PeopleRepository
	ragService      *rag.Service
	cfg             *config.Config
	logger          *slog.Logger
	agentLogger     *agentlog.Logger // Optional: for Scout agent logging

	// Image generation dependencies (wired via setters when the image
	// generator is enabled; nil otherwise → generate_image tool returns
	// a configuration error instead of silently failing).
	imageGen     ImageGenerator
	videoGen     VideoGenerator
	artifactRepo storage.ArtifactRepository
	fileStorage  files.Storage

	// fetcher backs the read_url tool (wired via SetFetcher when configured;
	// nil → read_url returns a configuration message instead of erroring).
	fetcher fetch.Fetcher

	// calcRunner backs the calculate tool (wired via SetCalcRunner; nil →
	// the tool reports the calculator as unavailable).
	calcRunner *calc.Runner

	// userRepo backs the privacy_mode tool (wired via SetUserRepository;
	// nil → the tool returns a configuration error).
	userRepo storage.UserRepository

	// msgRepo lets watch_video link saved notes to the current user message,
	// so session-aware retrieval offers them on follow-up turns. Optional:
	// without it the notes stay reachable through vector search only.
	msgRepo storage.MessageRepository

	// translator renders the watch_video prompt in the bot's language.
	translator *i18n.Translator

	// projectSvc backs the manage_project tool (wired via SetProjectService;
	// nil → the tool reports that project cards are unavailable).
	projectSvc *projects.Service
}

// ImageGenerator is the narrow interface performImageGeneration needs from
// the imagegen agent. Kept internal here so tests can substitute without
// pulling the agent package.
type ImageGenerator interface {
	Generate(ctx context.Context, req ImageGenRequest) (*ImageGenResponse, error)
}

// ImageGenRequest mirrors imagegen.Request using types local to this
// package. The bot-level wiring adapts between this type and the agent's
// own Request type.
type ImageGenRequest struct {
	UserID      storage.ScopeID
	Prompt      string
	InputImages []llm.FilePart
	AspectRatio string
	ImageSize   string
}

// ImageGenResponse mirrors imagegen.Response.
type ImageGenResponse struct {
	Images      []ImageGenImage
	TextContent string
}

// ImageGenImage is a single generated image (mirrors imagegen.DecodedImage).
type ImageGenImage struct {
	MimeType string
	Data     []byte
}

// NewToolExecutor creates a new ToolExecutor with required dependencies.
func NewToolExecutor(
	orClient llm.Client,
	factRepo storage.FactRepository,
	factHistoryRepo storage.FactHistoryRepository,
	cfg *config.Config,
	logger *slog.Logger,
) *ToolExecutor {
	return &ToolExecutor{
		orClient:        orClient,
		factRepo:        factRepo,
		factHistoryRepo: factHistoryRepo,
		cfg:             cfg,
		logger:          logger.With("component", "tool_executor"),
	}
}

// SetPeopleRepository sets the optional people repository.
func (e *ToolExecutor) SetPeopleRepository(repo storage.PeopleRepository) {
	e.peopleRepo = repo
}

// SetUserRepository wires the user repository. Required for the
// privacy_mode tool; without it the tool returns a configuration error.
func (e *ToolExecutor) SetUserRepository(repo storage.UserRepository) {
	e.userRepo = repo
}

// SetMessageRepository wires the message repository used to link
// watch_video notes to the current user message.
func (e *ToolExecutor) SetMessageRepository(repo storage.MessageRepository) {
	e.msgRepo = repo
}

// SetTranslator wires the translator used for localized tool prompts.
func (e *ToolExecutor) SetTranslator(t *i18n.Translator) {
	e.translator = t
}

// SetRAGService sets the optional RAG service for search tools.
func (e *ToolExecutor) SetRAGService(svc *rag.Service) {
	e.ragService = svc
}

// SetAgentLogger sets the optional agent logger for Scout logging.
func (e *ToolExecutor) SetAgentLogger(logger *agentlog.Logger) {
	e.agentLogger = logger
}

// SetImageGenerator wires the image-generation agent. Required for the
// generate_image tool; without it the tool returns a configuration error.
func (e *ToolExecutor) SetImageGenerator(gen ImageGenerator) {
	e.imageGen = gen
}

// SetArtifactRepository wires the artifact repository. Required for the
// generate_image tool (to persist generated images).
func (e *ToolExecutor) SetArtifactRepository(repo storage.ArtifactRepository) {
	e.artifactRepo = repo
}

// SetFileStorage wires the file storage. Required for the generate_image
// tool (to save output PNGs to disk with hashing/dedup).
func (e *ToolExecutor) SetFileStorage(fs files.Storage) {
	e.fileStorage = fs
}

// SetFetcher wires the web-page fetcher. Required for the read_url tool;
// without it the tool returns a configuration message.
func (e *ToolExecutor) SetFetcher(f fetch.Fetcher) {
	e.fetcher = f
}

// SetCalcRunner wires the calculator worker runner for the calculate tool.
func (e *ToolExecutor) SetCalcRunner(r *calc.Runner) {
	e.calcRunner = r
}

// ExecuteToolCall dispatches tool execution by name.
// Returns a Result with Content (fed back to the LLM) and any generated
// artifact IDs (for media-producing tools like generate_image).
func (e *ToolExecutor) ExecuteToolCall(ctx context.Context, cc CallContext, toolName string, arguments string) (result *Result, err error) {
	// One span per dispatched call. The tool.name attribute pivots across
	// all six handlers. When a handler makes its own downstream LLM call
	// (e.g. performModelTool → llm.CreateChatCompletion), the inner
	// span naturally nests here via ctx, which is the trace we want.
	ctx, span := otel.Tracer("github.com/runixer/laplaced/internal/bot/tools").Start(
		ctx, "tool_executor.ExecuteToolCall",
		trace.WithAttributes(
			attribute.String("tool.name", toolName),
			attribute.String("user.id", string(cc.UserID)),
			attribute.Int("tool.iteration", cc.Iteration),
		),
	)
	defer func() {
		span.SetAttributes(attribute.Bool("tool.ok", err == nil))
		if err != nil {
			span.SetAttributes(attribute.String("tool.error_kind", classifyToolError(err)))
		}
		if arguments != "" {
			obs.RecordContent(span, "tool.args", arguments)
		}
		if result != nil && result.Content != "" {
			obs.RecordContent(span, "tool.result", result.Content)
		}
		_ = obs.ObserveErr(span, err)
		span.End()
	}()

	// send_artifacts is a private-turn capability rather than a globally
	// configured model tool. Dispatch it before the config lookup, and enforce
	// the capability again at execution time.
	if toolName == "send_artifacts" {
		return e.performSendArtifacts(ctx, cc, arguments)
	}

	// Find tool config
	var matchedTool *config.ToolConfig
	for _, t := range e.cfg.Tools {
		if t.Name == toolName {
			matchedTool = &t
			break
		}
	}

	if matchedTool == nil {
		return nil, fmt.Errorf("unknown tool: %s", toolName)
	}

	// Parse arguments
	var args map[string]interface{}
	if err := json.Unmarshal([]byte(arguments), &args); err != nil {
		return nil, fmt.Errorf("failed to parse arguments: %w", err)
	}

	// Execute based on tool name
	switch matchedTool.Name {
	case "search_history":
		e.logger.Info("Executing history search tool", "tool", matchedTool.Name, "query", args["query"])
		return textResult(e.performHistorySearch(ctx, cc.UserID, args))

	case "manage_memory":
		e.logger.Info("Executing Manage Memory tool", "tool", matchedTool.Name)
		return textResult(e.performManageMemory(ctx, cc.UserID, args))

	case "privacy_mode":
		e.logger.Info("Executing privacy mode tool", "tool", matchedTool.Name, "action", args["action"])
		return textResult(e.performPrivacyMode(cc.UserID, args))

	case "search_people":
		e.logger.Info("Executing search people tool", "tool", matchedTool.Name, "query", args["query"])
		return textResult(e.performSearchPeople(ctx, cc.UserID, args))

	case "manage_people":
		e.logger.Info("Executing manage people tool", "tool", matchedTool.Name)
		return textResult(e.performManagePeople(ctx, cc.UserID, args))

	case "generate_image":
		e.logger.Info("Executing image generation tool", "tool", matchedTool.Name, "prompt", args["prompt"])
		return e.performImageGeneration(ctx, cc, args)

	case "generate_video":
		e.logger.Info("Executing video generation tool", "tool", matchedTool.Name, "prompt", args["prompt"])
		return e.performVideoGeneration(ctx, cc, args)

	case "read_url":
		e.logger.Info("Executing read_url tool", "tool", matchedTool.Name, "url", args["url"])
		return e.performReadURL(ctx, cc, args)

	case "manage_project":
		e.logger.Info("Executing manage project tool", "tool", matchedTool.Name, "action", args["action"])
		return e.performManageProject(ctx, cc, arguments)
	case "calculate":
		return e.performCalculate(ctx, cc, args)

	case "watch_video":
		e.logger.Info("Executing watch_video tool", "tool", matchedTool.Name, "url", args["url"], "rewatch", args["rewatch"])
		return e.performWatchVideo(ctx, cc, args)

	default:
		// Model tool (custom LLM)
		e.logger.Info("Executing model tool", "tool", matchedTool.Name, "model", matchedTool.Model, "query", args["query"])
		content, citations, mErr := e.performModelTool(ctx, cc.UserID, matchedTool.Model, args)
		if mErr != nil {
			return nil, mErr
		}
		// Surface how many sources the search returned; a content-bearing
		// result with zero citations means no links are possible this turn.
		span.SetAttributes(attribute.Int("tool.citations_count", len(citations)))
		return &Result{Content: content, Citations: citations}, nil
	}
}

// textResult wraps a (string, error) return into a (*Result, error) with no
// generated artifacts. Used by tools that only produce text output.
func textResult(content string, err error) (*Result, error) {
	if err != nil {
		return nil, err
	}
	return &Result{Content: content}, nil
}

// classifyToolError maps a tool-dispatch error to a stable kind attribute
// so TraceQL can group failures without grepping free-form messages. The
// classification is intentionally coarse — covers the failure modes that
// have actually shown up in prod, with a residual "unknown" for new shapes.
//
// The error string is stable enough to match: each value comes from a
// fmt.Errorf inside this package, not from underlying libs whose phrasing
// could shift between versions.
func classifyToolError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "unknown tool"):
		return "unknown_tool"
	case strings.Contains(msg, "failed to parse arguments"):
		return "bad_arguments"
	case strings.Contains(msg, "context deadline exceeded") || strings.Contains(msg, "context canceled"):
		return "context"
	}
	return "unknown"
}
