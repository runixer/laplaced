// Package prompts provides typed parameter structs for agent prompt templates.
// These structs are used with i18n.Translator.GetTemplate() to provide
// compile-time safety and IDE autocomplete for prompt parameters.
//
// Migration guide: Replace fmt.Sprintf positional args with struct fields.
// Example:
//
//	// Before: translator.Get(lang, "rag.enrichment_system_prompt", date, profile, topics)
//	// After:  translator.GetTemplate(lang, "rag.enrichment_system_prompt", prompts.EnricherParams{...})
package prompts

// EnricherParams for rag.enrichment_system_prompt template.
// The Enricher agent analyzes user queries and formulates search queries
// for vector retrieval of relevant conversation history.
type EnricherParams struct {
	Date         string // Current date for time-aware queries
	Profile      string // Formatted <user_profile> block
	RecentTopics string // Formatted <recent_topics> block
}

// EnricherUserParams for rag.enrichment_user_prompt template.
type EnricherUserParams struct {
	History string // Recent conversation history
	Query   string // Current user query
}

// SplitterParams for rag.topic_extraction_prompt template.
// The Splitter agent breaks down conversation logs into logical topics.
type SplitterParams struct {
	Profile      string // Formatted <user_profile> block
	RecentTopics string // Formatted <recent_topics> block
	Goal         string // Optional goal section (e.g., topic_extraction_goal_split for large topics)
	IsChannel    bool   // Channel scope: topics summarise multi-participant discussion (Phase 6)
}

// ReactorParams for reactor.system_prompt template.
// The Reactor agent decides whether to add an emoji reaction to a user message.
type ReactorParams struct {
	Date      string // Current date
	Profile   string // Formatted <user_profile> block
	Reactions string // Allowed reaction tokens, space-joined
}

// ReactorUserParams for reactor.user_prompt template.
type ReactorUserParams struct {
	History string // Recent conversation history
	Message string // The message group text the bot may react to
}

// MergerParams for rag.topic_consolidation_system_prompt template.
// The Merger agent determines whether consecutive topics should be merged.
type MergerParams struct {
	Profile      string // Formatted <user_profile> block
	RecentTopics string // Formatted <recent_topics> block
}

// MergerUserParams for rag.topic_consolidation_user_prompt template.
type MergerUserParams struct {
	Topic1Summary string // First topic summary
	Topic2Summary string // Second topic summary
}

// RerankerParams for rag.reranker_system_prompt template.
// The Reranker agent selects relevant topics from memory candidates.
type RerankerParams struct {
	Profile       string // Formatted <user_profile> block
	RecentTopics  string // Formatted <recent_topics> block
	MaxTopics     int    // Maximum topics in final selection
	MinCandidates int    // Minimum candidates to consider before filtering
	MaxCandidates int    // Maximum candidates to load
	MaxPeople     int    // v0.6.0 - Maximum people in final selection
	MaxArtifacts  int    // v0.6.0 - Maximum artifacts in final selection
	HasProjects   bool   // project candidates present → emit the projects section
	MaxProjects   int    // Maximum projects in final selection
}

// RerankerUserParams for rag.reranker_user_prompt template.
type RerankerUserParams struct {
	Date               string // Current date
	Query              string // Original user query
	EnrichedQuery      string // Extended search context from Enricher
	CurrentMessages    string // Recent conversation messages
	Candidates         string // Formatted candidate list (ID | Date | Size | Topic)
	PeopleCandidates   string // Formatted people candidate list (v0.5.1)
	ArtifactCandidates string // Formatted artifact candidate list (v0.6.0)
	ProjectCandidates  string // Formatted open-project list (empty when the user has none)
}

// ArchivistParams for memory.system_prompt template.
// The Archivist agent extracts and manages facts and people from conversations.
// Note: Facts are now ONLY about User. Info about other people goes to the `people` table.
type ArchivistParams struct {
	Date           string // Current date
	UserFactsLimit int    // Maximum facts allowed for user
	UserFactsCount int    // Current count of user facts
	UserFacts      string // Formatted existing facts about user
	Conversation   string // Conversation to analyze
	KnownPeople    string // Formatted known people names for dedup (v0.5.1)
	IsChannel      bool   // Channel scope: facts are about the channel + participants (Phase 6)
}

// LaplaceParams for bot.system_prompt template.
// The main chat agent system prompt.
type LaplaceParams struct {
	Date         string // Current request reference date
	BotName      string // Bot's name (e.g., "Laplaced")
	Platform     string // Chat platform shown to the model (e.g., "Telegram", "Time")
	KatexMath    bool   // platform renders LaTeX via KaTeX → emit math-formatting rules
	RichMarkdown bool   // Telegram Rich renderer needs explicit GFM block boundaries
	IsChannel    bool   // multi-participant channel scope → emit channel-context framing (Phase 6)
	ReadURL      bool   // read_url tool exposed in cfg.Tools → emit the READ protocol section
	WatchVideo   bool   // watch_video tool exposed in cfg.Tools → emit the WATCH protocol section
	Projects     bool   // project cards active (cfg.ProjectsActive) → emit the PROJECTS protocol section
	Calculate    bool   // calculate tool exposed in cfg.Tools → emit the CALCULATIONS protocol section
}

// ExtractorParams for extractor.system_prompt template.
// The Extractor agent processes multimedia files and extracts structured content.
type ExtractorParams struct {
	BotName      string // Bot's name (e.g., "Laplaced")
	Profile      string // Formatted <user_profile> block
	RecentTopics string // Formatted <recent_topics> block
	InnerCircle  string // Formatted <inner_circle> block
}

// ExtractorUserParams for extractor.user_prompt template.
// User prompt for extractor with file metadata.
type ExtractorUserParams struct {
	OriginalName string // Original filename
	FileType     string // File type (image, audio, pdf, etc.)
	MimeType     string // MIME type
	FileSize     int64  // File size in bytes
	UserContext  string // User's message text when file was sent (v0.6.0)
}
