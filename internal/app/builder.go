package app

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/runixer/laplaced/internal/agent"
	"github.com/runixer/laplaced/internal/agent/archivist"
	"github.com/runixer/laplaced/internal/agent/enricher"
	"github.com/runixer/laplaced/internal/agent/extractor"
	"github.com/runixer/laplaced/internal/agent/laplace"
	"github.com/runixer/laplaced/internal/agent/merger"
	"github.com/runixer/laplaced/internal/agent/reactor"
	"github.com/runixer/laplaced/internal/agent/reranker"
	"github.com/runixer/laplaced/internal/agent/splitter"
	"github.com/runixer/laplaced/internal/agentlog"
	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/files"
	"github.com/runixer/laplaced/internal/i18n"
	"github.com/runixer/laplaced/internal/llm"
	"github.com/runixer/laplaced/internal/memory"
	"github.com/runixer/laplaced/internal/projects"
	"github.com/runixer/laplaced/internal/rag"
	"github.com/runixer/laplaced/internal/storage"
)

// Services holds all initialized services and agents.
// This struct is returned by SetupServices to provide all dependencies
// in a single call, eliminating code duplication between main bot and testbot.
type Services struct {
	// All agents
	EnricherAgent  *enricher.Enricher
	ReactorAgent   *reactor.Reactor
	SplitterAgent  *splitter.Splitter
	MergerAgent    *merger.Merger
	ArchivistAgent *archivist.Archivist
	RerankerAgent  *reranker.Reranker
	ExtractorAgent *extractor.Extractor
	LaplaceAgent   *laplace.Laplace

	// Services
	MemoryService  *memory.Service
	RAGService     *rag.Service
	ContextService *agent.ContextService
	AgentLogger    *agentlog.Logger
	AgentExecutor  *agent.Executor
	Translator     *i18n.Translator
	FileStorage    files.Storage
	LLMClient      llm.Client
	// ProjectService keeps project cards; nil when the feature is off.
	ProjectService *projects.Service
}

// NewArtifactStorage selects the artifact blob backend from config: an
// artifacts.s3 block switches to S3, otherwise the local disk store backs
// StoragePath. Capability-driven, so the home deployment (no s3 block) is
// byte-identical to before.
func NewArtifactStorage(ctx context.Context, cfg *config.Config, logger *slog.Logger) (files.Storage, error) {
	// Only stand up the S3 client when artifacts are actually on. A disabled
	// system with a (possibly incomplete) s3 block — which Validate skips, since
	// it gates on Enabled — must not build or fail on an unused backend; fall
	// back to the cheap, never-erroring local store.
	if s3 := cfg.Artifacts.S3; cfg.Artifacts.Enabled && s3 != nil {
		store, err := files.NewS3Storage(ctx, files.S3Options{
			Endpoint:  s3.Endpoint,
			Region:    s3.Region,
			Bucket:    s3.Bucket,
			AccessKey: s3.AccessKey,
			SecretKey: s3.SecretKey,
		}, logger)
		if err != nil {
			return nil, fmt.Errorf("init s3 artifact storage: %w", err)
		}
		logger.Info("artifact storage backend: s3", "bucket", s3.Bucket, "endpoint", s3.Endpoint)
		return store, nil
	}
	logger.Info("artifact storage backend: local disk", "storage_path", cfg.Artifacts.StoragePath)
	return files.NewFileStorage(cfg.Artifacts.StoragePath, logger), nil
}

// SetupServices initializes all core services and agents.
// This function is called by both the main bot and testbot to eliminate
// ~150 lines of duplicated code.
//
// The caller is responsible for:
// - Starting the RAG service (ragService.Start(ctx))
// - Stopping services when done (ragService.Stop(), store.Close())
func SetupServices(
	ctx context.Context,
	logger *slog.Logger,
	cfg *config.Config,
	store *storage.Store,
	client llm.Client,
	translator *i18n.Translator,
) (*Services, error) {
	// Validate inputs
	if logger == nil {
		return nil, fmt.Errorf("logger is required")
	}
	if cfg == nil {
		return nil, fmt.Errorf("config is required")
	}
	if store == nil {
		return nil, fmt.Errorf("store is required")
	}
	if client == nil {
		return nil, fmt.Errorf("llm client is required")
	}
	if translator == nil {
		return nil, fmt.Errorf("translator is required")
	}

	services := &Services{LLMClient: client}

	// Create agent logger for debugging LLM calls
	services.AgentLogger = agentlog.NewLogger(store, logger, cfg.Server.DebugMode)

	// Create file storage for artifacts (local disk or S3, per config)
	fileStorage, err := NewArtifactStorage(ctx, cfg, logger)
	if err != nil {
		return nil, err
	}
	services.FileStorage = fileStorage

	// Create context service for shared user context across agents
	services.ContextService = agent.NewContextService(store, store, cfg, logger)
	services.ContextService.SetPeopleRepository(store)
	services.ContextService.SetScopeRepository(store)

	// Create agent executor for LLM calls
	services.AgentExecutor = agent.NewExecutor(client, services.AgentLogger, logger)

	// Create agents
	services.EnricherAgent = enricher.New(services.AgentExecutor, translator, cfg)
	services.ReactorAgent = reactor.New(services.AgentExecutor, translator, cfg)
	services.SplitterAgent = splitter.New(services.AgentExecutor, translator, cfg, store, store)
	services.MergerAgent = merger.New(services.AgentExecutor, translator, cfg, store, store)
	services.ArchivistAgent = archivist.New(services.AgentExecutor, translator, cfg, logger, services.AgentLogger)
	services.RerankerAgent = reranker.New(client, cfg, logger, translator, store, services.AgentLogger)
	services.ExtractorAgent = extractor.New(services.AgentExecutor, translator, cfg, logger, services.FileStorage, client, store)

	// Register agents in registry for discovery
	agentRegistry := agent.NewRegistry()
	agentRegistry.Register(services.EnricherAgent)
	agentRegistry.Register(services.ReactorAgent)
	agentRegistry.Register(services.SplitterAgent)
	agentRegistry.Register(services.MergerAgent)
	agentRegistry.Register(services.ArchivistAgent)
	agentRegistry.Register(services.RerankerAgent)
	agentRegistry.Register(services.ExtractorAgent)
	logger.Info("Agent registry initialized", "agents", len(agentRegistry.List()))

	// Create memory service
	services.MemoryService = memory.NewService(logger, cfg, store, store, store, client, translator)
	services.MemoryService.SetAgentLogger(services.AgentLogger)
	services.MemoryService.SetArchivistAgent(services.ArchivistAgent)
	services.MemoryService.SetPeopleRepository(store)
	services.MemoryService.SetScopeRepository(store)
	services.ArchivistAgent.SetPeopleRepository(store)

	// Create RAG service using fluent builder API
	services.RAGService, err = rag.NewServiceBuilder().
		WithLogger(logger).
		WithConfig(cfg).
		WithLLMClient(client).
		WithTopicRepository(store).
		WithFactRepository(store).
		WithFactHistoryRepository(store).
		WithMessageRepository(store).
		WithMaintenanceRepository(store).
		WithMemoryService(services.MemoryService).
		WithTranslator(translator).
		// Optional agents
		WithEnricher(services.EnricherAgent).
		WithSplitter(services.SplitterAgent).
		WithMerger(services.MergerAgent).
		WithReranker(services.RerankerAgent).
		WithExtractor(services.ExtractorAgent).
		// Optional repos
		WithPeopleRepository(store).
		WithArtifactRepository(store).
		WithUserRepository(store).
		WithScopeRepository(store).
		// Optional services
		WithAgentLogger(services.AgentLogger).
		WithContextService(services.ContextService).
		Build()

	if err != nil {
		return nil, fmt.Errorf("failed to build RAG service: %w", err)
	}

	services.MemoryService.SetVectorSearcher(services.RAGService)
	services.MemoryService.SetTopicRepository(store)

	// Create Laplace (main chat agent)
	// Note: Laplace is not registered in the agent registry because it has a different
	// interface (requires ToolHandler for tool execution callbacks)
	services.LaplaceAgent = laplace.New(cfg, client, services.RAGService, store, store, store, translator, logger)
	services.LaplaceAgent.SetAgentLogger(services.AgentLogger)
	if cfg.Artifacts.Enabled {
		services.LaplaceAgent.SetFileStorage(services.FileStorage)
	}
	if cfg.ProjectsActive() {
		services.ProjectService = projects.NewService(store, cfg.Projects, logger)
		services.LaplaceAgent.SetProjectService(services.ProjectService)
	}

	services.Translator = translator

	return services, nil
}
