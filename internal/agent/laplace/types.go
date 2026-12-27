package laplace

import (
	"context"
	"time"

	"github.com/runixer/laplaced/internal/agentlog"
	"github.com/runixer/laplaced/internal/artifactdelivery"
	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/llm"
	"github.com/runixer/laplaced/internal/rag"
	"github.com/runixer/laplaced/internal/storage"
)

// Request contains all inputs for Laplace agent execution.
type Request struct {
	UserID storage.ScopeID

	// Message content
	HistoryContent      string        // Full message content for history storage
	RawQuery            string        // Raw text for RAG query
	CurrentMessageParts []interface{} // Multimodal parts (text, images, audio)

	// Telegram context (for intermediate messages)
	ChatID          int64
	MessageThreadID int
	ReplyToMsgID    int

	// UseStreaming switches the agent to SSE streaming mode. When true, the
	// final iteration's content is delivered via OnContentDelta as deltas
	// arrive (instead of returned as a single buffered string). The non-final
	// (tool-call) iterations still buffer normally and route any pre-tool
	// content via OnIntermediateMessage.
	UseStreaming bool

	// RichOutput tells prompt construction that this exact turn is eligible for
	// Telegram Rich Message delivery. It is per-turn (canary-aware), not a
	// process-wide transport capability; shadow/off turns keep legacy guidance.
	RichOutput bool

	// Chat is the per-sender model and thinking level resolved by the caller
	// (see config.AgentsConfig.ChatSettingsFor). Empty fields fall back to the
	// global chat settings.
	Chat config.ChatSettings

	// TrustedArtifactIDs are app-resolved artifacts attached to the current
	// message. They are never inferred from user-authored text. Execute combines
	// them with app-owned artifact context before exposing the allowlist to tool
	// handlers; send_artifacts must still re-check ownership at execution time.
	TrustedArtifactIDs []int64

	// CurrentArtifactIDs are the stored artifacts of the files attached to the
	// current message, set by the message pipeline on every transport. Their
	// bytes are already in CurrentMessageParts, so retrieval never recalls
	// them as memory. Unlike TrustedArtifactIDs this grants no tool access.
	CurrentArtifactIDs []int64

	// Callbacks for Telegram actions
	OnIntermediateMessage func(text string)                // Called when tool call has intermediate text
	OnContentDelta        func(text string)                // Streaming: called for each user-visible content fragment in the final iteration
	OnToolStart           func(toolName, arguments string) // Called before each tool execution; receives the tool name and raw arguments JSON so callers can show a localized status
	OnRAGEnriched         func(enrichedQuery string)       // Called once after context loading completes, when the enricher produced a non-empty rephrased query
}

// ContextTokenEstimates contains model-agnostic text estimates. Media tokens
// are intentionally excluded and provider-reported usage remains authoritative.
type ContextTokenEstimates struct {
	SystemPrompt  int
	MemoryContext int
	FinalTotal    int
}

// Response contains the result of Laplace agent execution.
type Response struct {
	// Main response
	Content string

	// GeneratedArtifactIDs is the backward-compatible ordered ID projection for
	// artifacts produced during this Execute call. New delivery code should use
	// GeneratedArtifacts because not every generated image is sent as a preview.
	GeneratedArtifactIDs []int64

	// GeneratedArtifacts and SelectedArtifacts carry transport-neutral delivery
	// intent out of the tool loop. Their order is tool-loop iteration, declared
	// tool-call order, then provider output order. They are side channels and are
	// never rendered into model-authored prose.
	GeneratedArtifacts []artifactdelivery.Generated
	SelectedArtifacts  []artifactdelivery.Selected

	// Error (non-nil if execution failed after partial completion)
	// When set, Content may be empty or partial, but other fields (tokens, timing, turns) are valid
	Error error

	// Model is the chat model this turn actually used.
	Model string

	// Token usage
	PromptTokens     int
	CompletionTokens int
	TotalCost        *float64
	TokenEstimates   ContextTokenEstimates

	// Timing
	LLMDuration  time.Duration
	ToolDuration time.Duration
	TotalTurns   int

	// FirstContentDelay is the time from the start of the final-iteration
	// LLM call to the first user-visible content delta. Set only when
	// streaming was used and the final iteration produced content.
	// Zero in non-streaming mode and when the response was content-empty.
	FirstContentDelay time.Duration

	// RAG info for logging
	RAGInfo *rag.RetrievalDebugInfo

	// Debug info
	Messages          []llm.Message // Full conversation for logging
	ConversationTurns *agentlog.ConversationTurns

	// Anomaly signals for the orchestrator to surface as bot.anomaly.*
	// span attributes on bot.processMessageGroup. WasEmpty marks an
	// originally-empty completion that was replaced with the localized
	// fallback. WasSanitized marks a completion that had hallucination
	// artifacts stripped; OriginalContent then carries the pre-strip text
	// for triage (recorded as a span event when content tracing is on).
	WasEmpty        bool
	WasSanitized    bool
	OriginalContent string

	// StrippedURLs lists source links whose URL did not match any URL returned
	// by a search tool this turn and were therefore unwrapped to plain text by
	// the citation guard. Non-empty means the model tried to invent or alter a
	// URL; surfaced as bot.anomaly.fabricated_url.
	StrippedURLs []string
}

// ToolCallContext carries execution context for a tool call: the owning user
// and any image parts from the current user message (so tools that edit/combine
// images — e.g. generate_image — can access attached photos automatically).
type ToolCallContext struct {
	UserID               storage.ScopeID
	CurrentMessageImages []llm.FilePart
	// TrustedArtifactIDs is the stable, deduplicated allowlist assembled by the
	// application and Laplace context. It excludes IDs mentioned only in the
	// current user's free text and excludes artifacts generated in this turn.
	TrustedArtifactIDs []int64
	// GeneratedInputArtifactIDs contains outputs confirmed by earlier tool-loop
	// iterations in this Execute call. They may be used as generate_image edit
	// inputs, but are deliberately separate from TrustedArtifactIDs so
	// send_artifacts cannot override their already-declared delivery_mode.
	GeneratedInputArtifactIDs []int64
	// ArtifactDeliveryEnabled is the runtime authorization bit for
	// send_artifacts. Tool visibility guides the model; handlers must fail
	// closed on this independent per-turn capability as defense in depth.
	ArtifactDeliveryEnabled bool
	// Iteration is the 1-based tool-loop iteration this dispatch belongs
	// to. Recorded on the tool_executor span as tool.iteration so traces
	// can answer "which turn dispatched this tool" without matching by
	// timestamp. Zero/unset is acceptable for non-laplace callers.
	Iteration int
	// ChatModel is the model this turn runs on (user overrides applied).
	// Tools that call a model on the user's behalf (watch_video) reuse it.
	ChatModel string
}

// ToolResult is the richer return type for tool execution. Content is fed back
// to the LLM; artifact fields are typed side channels collected for delivery
// after the final model response. GeneratedArtifactIDs remains for adapters
// built before the transport-neutral delivery contract.
type ToolResult struct {
	Content              string
	GeneratedArtifactIDs []int64
	GeneratedArtifacts   []artifactdelivery.Generated
	SelectedArtifacts    []artifactdelivery.Selected
	// Citations are source URLs returned by web-search tools, used by the
	// citation guard to strip links the model invented. Nil for other tools.
	Citations []llm.Citation
	// Rejected marks a call refused with instructions the model can act on.
	// If it happens on the last tool round, the loop allows one more round
	// to correct it.
	Rejected bool
}

// ToolHandler defines the interface for executing tool calls.
// This allows bot package to provide Telegram-aware implementations.
type ToolHandler interface {
	// ExecuteToolCall executes a single tool call and returns the result.
	ExecuteToolCall(ctx context.Context, tcc ToolCallContext, toolName, arguments string) (*ToolResult, error)
}

// ContextData contains pre-built context for LLM.
type ContextData struct {
	// User identification
	UserID storage.ScopeID // v0.6.0: User ID for artifact loading

	// System prompt components
	BaseSystemPrompt string
	ProfileFacts     string
	RecentTopics     string
	InnerCircle      string // v0.5.1: People from Work_Inner + Family circles

	// Session history
	RecentHistory []storage.Message
	// HistoryAttachments are files the user attached to earlier session
	// messages, keyed by history message id (see loadHistoryAttachments).
	HistoryAttachments map[int64][]storage.Artifact

	// RAG results
	RAGResults          []rag.TopicSearchResult
	ArtifactResults     []rag.ArtifactResult // v0.6.0: Artifact summary matches
	SelectedArtifactIDs []int64              // v0.6.0: Artifact IDs selected by reranker for full content loading
	RAGInfo             *rag.RetrievalDebugInfo
	RelevantPeople      []storage.Person // v0.5.1: People selected by reranker
	// ProjectsContext is the rendered <user_projects> block: the index of open
	// projects plus the full cards chosen for this turn ("" when none).
	ProjectsContext string
	// ProjectCardIDs are the projects whose full card is in ProjectsContext.
	ProjectCardIDs []int64
	TokenEstimates ContextTokenEstimates
}
