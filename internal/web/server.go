package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/runixer/laplaced/internal/bot"
	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/files"
	"github.com/runixer/laplaced/internal/memory"
	"github.com/runixer/laplaced/internal/rag"
	"github.com/runixer/laplaced/internal/storage"
	"github.com/runixer/laplaced/internal/telegram"
	"github.com/runixer/laplaced/internal/ui"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const metricsNamespace = "laplaced"

var (
	memoryFactsCount = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: metricsNamespace,
			Subsystem: "memory",
			Name:      "facts_count",
			Help:      "Total number of facts in memory per user and type",
		},
		[]string{"user_id", "type"},
	)
	memoryStaleness = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: metricsNamespace,
			Subsystem: "memory",
			Name:      "staleness_days",
			Help:      "Average age of facts in days per user",
		},
		[]string{"user_id"},
	)
	userInfo = prometheus.NewGaugeVec(
		prometheus.GaugeOpts{
			Namespace: metricsNamespace,
			Name:      "user_info",
			Help:      "User information for label joins (value always 1)",
		},
		[]string{"user_id", "username", "first_name"},
	)
)

func init() {
	prometheus.MustRegister(memoryFactsCount)
	prometheus.MustRegister(memoryStaleness)
	prometheus.MustRegister(userInfo)
}

// getClientIP extracts the real client IP from the request.
// It checks X-Forwarded-For and X-Real-IP headers (set by reverse proxies like traefik),
// falling back to RemoteAddr if no proxy headers are present.
func getClientIP(r *http.Request) string {
	// X-Forwarded-For may contain multiple IPs: "client, proxy1, proxy2"
	// The first one is the original client IP
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		if idx := strings.Index(xff, ","); idx != -1 {
			return strings.TrimSpace(xff[:idx])
		}
		return strings.TrimSpace(xff)
	}

	// X-Real-IP is typically set by nginx/traefik
	if xrip := r.Header.Get("X-Real-IP"); xrip != "" {
		return xrip
	}

	// Fallback to RemoteAddr (strips port if present)
	addr := r.RemoteAddr
	if idx := strings.LastIndex(addr, ":"); idx != -1 {
		return addr[:idx]
	}
	return addr
}

// BotInterface is an interface that abstracts the bot's functionality needed by the web server.
type BotInterface interface {
	HandleUpdateAsync(ctx context.Context, update json.RawMessage, remoteAddr string)
	API() telegram.BotAPI
	GetActiveSessions() ([]rag.ActiveSessionInfo, error)
	ForceCloseSession(ctx context.Context, userID storage.ScopeID) (int, error)
	ForceCloseSessionWithProgress(ctx context.Context, userID storage.ScopeID, onProgress rag.ProgressCallback) (*rag.ProcessingStats, error)
	SendTestMessage(ctx context.Context, userID storage.ScopeID, text string, saveToHistory bool) (*rag.TestMessageResult, error)
	// IsAllowedScope authorizes a scope id against the allowlists of all
	// transports (Telegram + Mattermost), not just Telegram.
	IsAllowedScope(scopeID storage.ScopeID) bool
}

// dashboardStatsCache holds cached dashboard stats with TTL
type dashboardStatsCache struct {
	mu      sync.RWMutex
	entries map[storage.ScopeID]*dashboardStatsCacheEntry
	ttl     time.Duration
}

type dashboardStatsCacheEntry struct {
	stats   *storage.DashboardStats
	expires time.Time
}

func newDashboardStatsCache(ttl time.Duration) *dashboardStatsCache {
	return &dashboardStatsCache{
		entries: make(map[storage.ScopeID]*dashboardStatsCacheEntry),
		ttl:     ttl,
	}
}

func (c *dashboardStatsCache) Get(userID storage.ScopeID) (*storage.DashboardStats, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	entry, ok := c.entries[userID]
	if !ok || time.Now().After(entry.expires) {
		return nil, false
	}
	return entry.stats, true
}

func (c *dashboardStatsCache) Set(userID storage.ScopeID, stats *storage.DashboardStats) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.entries[userID] = &dashboardStatsCacheEntry{
		stats:   stats,
		expires: time.Now().Add(c.ttl),
	}
}

type Server struct {
	cfg             *config.Config
	factRepo        storage.FactRepository
	userRepo        storage.UserRepository
	statsRepo       storage.StatsRepository
	topicRepo       storage.TopicRepository
	msgRepo         storage.MessageRepository
	factHistoryRepo storage.FactHistoryRepository
	maintenanceRepo storage.MaintenanceRepository
	agentLogRepo    storage.AgentLogRepository
	peopleRepo      storage.PeopleRepository
	projectRepo     storage.ProjectRepository
	scopeRepo       storage.ScopeRepository
	artifactRepo    storage.ArtifactRepository
	fileStorage     files.Storage
	bot             BotInterface
	rag             rag.MaintenanceService
	logger          *slog.Logger
	renderer        *ui.Renderer
	ctx             context.Context // Server's parent context for webhook processing
	statsCache      *dashboardStatsCache
	wg              sync.WaitGroup
}

func NewServer(ctx context.Context, logger *slog.Logger, cfg *config.Config, factRepo storage.FactRepository, userRepo storage.UserRepository, statsRepo storage.StatsRepository, topicRepo storage.TopicRepository, msgRepo storage.MessageRepository, factHistoryRepo storage.FactHistoryRepository, maintenanceRepo storage.MaintenanceRepository, artifactRepo storage.ArtifactRepository, bot BotInterface, rag rag.MaintenanceService) (*Server, error) {
	renderer, err := ui.NewRenderer()
	if err != nil {
		return nil, fmt.Errorf("failed to initialize renderer: %w", err)
	}

	return &Server{
		cfg:             cfg,
		factRepo:        factRepo,
		userRepo:        userRepo,
		statsRepo:       statsRepo,
		topicRepo:       topicRepo,
		msgRepo:         msgRepo,
		factHistoryRepo: factHistoryRepo,
		maintenanceRepo: maintenanceRepo,
		artifactRepo:    artifactRepo,
		bot:             bot,
		rag:             rag,
		logger:          logger.With("component", "web_server"),
		renderer:        renderer,
		statsCache:      newDashboardStatsCache(5 * time.Minute),
		ctx:             ctx,
	}, nil
}

// SetAgentLogRepo sets the agent log repository (used for debug UI)
func (s *Server) SetAgentLogRepo(repo storage.AgentLogRepository) {
	s.agentLogRepo = repo
}

// SetProjectRepository sets the project-card repository for the projects page.
func (s *Server) SetProjectRepository(repo storage.ProjectRepository) {
	s.projectRepo = repo
}

// SetPeopleRepository sets the people repository (v0.5.1)
func (s *Server) SetPeopleRepository(repo storage.PeopleRepository) {
	s.peopleRepo = repo
}

// SetScopeRepository sets the scope repository, letting the dashboard label
// channel scopes (Time O/P/G) distinctly from person scopes. Optional: when
// unset (no resolver), every scope renders as a user.
func (s *Server) SetScopeRepository(repo storage.ScopeRepository) {
	s.scopeRepo = repo
}

// SetArtifactRepository sets the artifact repository (for debug UI).
func (s *Server) SetArtifactRepository(repo storage.ArtifactRepository) {
	s.artifactRepo = repo
}

// SetFileStorage wires the artifact blob store used by the download handler to
// read artifact bytes (local disk or S3). Optional: when unset, downloads 500.
func (s *Server) SetFileStorage(fs files.Storage) {
	s.fileStorage = fs
}

func (s *Server) Start(ctx context.Context) error {
	// Check and generate password if needed
	if s.cfg.Server.Auth.Enabled && s.cfg.Server.Auth.Password == "" {
		bytes := make([]byte, 6) // 12 hex chars
		if _, err := rand.Read(bytes); err != nil {
			return fmt.Errorf("failed to generate random password: %w", err)
		}
		s.cfg.Server.Auth.Password = hex.EncodeToString(bytes)
		fmt.Printf("\n⚠️  Web UI password not set, generated: %s\n\n", s.cfg.Server.Auth.Password)
		s.logger.Info("Web UI password auto-generated (see console output)")
	}

	mux := http.NewServeMux()

	// Register debug routes only if enabled
	if s.cfg.Server.DebugMode {
		mux.HandleFunc("/ui/stats", instrumentHandler("stats", s.statsHandler))
		mux.HandleFunc("/ui/debug/sessions", instrumentHandler("debug_sessions", s.sessionsHandler))
		mux.HandleFunc("/ui/debug/sessions/process", instrumentHandler("debug_sessions_process", s.sessionsProcessSSEHandler))
		mux.HandleFunc("/ui/debug/chat", instrumentHandler("debug_chat", s.debugChatHandler))
		mux.HandleFunc("/ui/debug/chat/send", instrumentHandler("debug_chat_send", s.debugChatSendHandler))
		mux.HandleFunc("/ui/debug/split", instrumentHandler("debug_split", s.splitTopicsHandler))
		mux.HandleFunc("/ui/debug/database", instrumentHandler("debug_database", s.databaseMaintenanceHandler))
		mux.HandleFunc("/ui/debug/database/health", instrumentHandler("debug_database_health", s.databaseHealthHandler))
		mux.HandleFunc("/ui/debug/database/repair", instrumentHandler("debug_database_repair", s.databaseRepairHandler))
		mux.HandleFunc("/ui/debug/database/contamination", instrumentHandler("debug_database_contamination", s.databaseContaminationHandler))
		mux.HandleFunc("/ui/debug/database/contamination/fix", instrumentHandler("debug_database_contamination_fix", s.databaseContaminationFixHandler))
		mux.HandleFunc("/ui/debug/database/purge", instrumentHandler("debug_database_purge", s.databasePurgeHandler))

		// Agent log pages
		mux.HandleFunc("/ui/agents/laplace", instrumentHandler("agent_laplace", s.agentLogHandler("laplace", "Laplace", "robot", "Main chat bot - processes user messages and generates responses")))
		mux.HandleFunc("/ui/agents/reactor", instrumentHandler("agent_reactor", s.agentLogHandler("reactor", "Reactor", "emoji-smile", "Decides emoji reactions to user messages")))
		mux.HandleFunc("/ui/agents/reranker", instrumentHandler("agent_reranker", s.agentLogHandler("reranker", "Reranker", "funnel", "Filters and ranks retrieved topics by relevance")))
		mux.HandleFunc("/ui/agents/archivist", instrumentHandler("agent_archivist", s.agentLogHandler("archivist", "Archivist", "archive", "Extracts facts from conversations for long-term memory")))
		mux.HandleFunc("/ui/agents/splitter", instrumentHandler("agent_splitter", s.agentLogHandler("splitter", "Splitter", "scissors", "Splits conversations into topics")))
		mux.HandleFunc("/ui/agents/merger", instrumentHandler("agent_merger", s.agentLogHandler("merger", "Merger", "intersect", "Verifies if topics should be merged")))
		mux.HandleFunc("/ui/agents/enricher", instrumentHandler("agent_enricher", s.agentLogHandler("enricher", "Enricher", "magic", "Expands user queries for better retrieval")))
		mux.HandleFunc("/ui/agents/scout", instrumentHandler("agent_scout", s.agentLogHandler("scout", "Scout", "search", "Web search tool execution logs")))
		mux.HandleFunc("/ui/agents/fetcher", instrumentHandler("agent_fetcher", s.agentLogHandler("fetcher", "Fetcher", "globe", "read_url page-fetch logs")))
		mux.HandleFunc("/ui/agents/video_watcher", instrumentHandler("agent_video_watcher", s.agentLogHandler("video_watcher", "Video Watcher", "play-btn", "watch_video YouTube viewing logs")))
		mux.HandleFunc("/ui/agents/extractor", instrumentHandler("agent_extractor", s.agentLogHandler("extractor", "Extractor", "file-earmark-text", "Processes uploaded files into searchable chunks")))

		// Agent log API endpoints
		mux.HandleFunc("/api/agent-log/", instrumentHandler("api_agent_log", s.agentLogDetailHandler))

		// Memory pages
		mux.HandleFunc("/ui/debug/people", instrumentHandler("debug_people", s.peopleHandler))
		mux.HandleFunc("/ui/debug/facts", instrumentHandler("debug_facts", s.factsHandler))
		mux.HandleFunc("/ui/debug/projects", instrumentHandler("debug_projects", s.projectsHandler))
		mux.HandleFunc("/ui/debug/topics", instrumentHandler("debug_topics", s.topicsHandler))
		mux.HandleFunc("/ui/debug/artifacts", instrumentHandler("debug_artifacts", s.artifactsHandler))
		mux.HandleFunc("/ui/debug/artifacts/download", instrumentHandler("debug_artifacts_download", s.artifactDownloadHandler))

		// Redirect /ui/ to /ui/stats
		mux.HandleFunc("/ui/", func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/ui/" {
				http.Redirect(w, r, "/ui/stats", http.StatusFound)
			} else {
				http.NotFound(w, r)
			}
		})
		s.logger.Info("Debug endpoints enabled at /ui/")
	}

	// Always register healthz and webhook
	mux.HandleFunc("/healthz", instrumentHandler("healthz", s.healthzHandler))
	if s.cfg.Telegram.WebhookPath != "" {
		mux.HandleFunc("/telegram/"+s.cfg.Telegram.WebhookPath, instrumentHandler("webhook", s.webhookHandler))
	}
	mux.Handle("/metrics", promhttp.Handler())

	// Serve static files (favicon, logo, etc.)
	mux.HandleFunc("/favicon.ico", s.faviconHandler)
	mux.HandleFunc("/static/logo.svg", s.logoHandler)

	// Wrap the mux with middlewares
	// Chain: Logging -> Auth -> Mux
	handler := s.basicAuthMiddleware(mux)
	handler = s.loggingMiddleware(handler)

	server := &http.Server{
		Addr:              ":" + s.cfg.Server.ListenPort,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() { // #nosec G118 -- detached ctx is intentional: parent ctx is already done here; need fresh ctx to let Shutdown drain
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			s.logger.Error("web server shutdown failed", "error", err)
		}
	}()

	// Update metrics immediately on startup, then periodically
	s.updateMetrics()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.updateMetrics()
			}
		}
	}()

	s.logger.Info("Starting web server", "port", s.cfg.Server.ListenPort)
	err := server.ListenAndServe()
	if err != http.ErrServerClosed {
		return err
	}
	s.wg.Wait() // Wait for background goroutines to finish
	return nil
}

func (s *Server) updateMetrics() {
	if s.factRepo == nil || s.userRepo == nil {
		return
	}

	// Update active sessions count (unprocessed messages waiting for archival)
	if s.bot != nil {
		sessions, err := s.bot.GetActiveSessions()
		if err != nil {
			s.logger.Error("failed to get active sessions for metrics", "error", err)
		} else {
			bot.SetActiveSessions(len(sessions))
		}
	}

	// Get all users for per-user metrics
	users, err := s.userRepo.GetAllUsers()
	if err != nil {
		s.logger.Error("failed to get users for metrics", "error", err)
		return
	}

	// Update user info metric (for label joins in Grafana)
	for _, user := range users {
		userIDStr := user.ID.String()
		userInfo.WithLabelValues(userIDStr, user.Username, user.FirstName).Set(1)
	}

	// Update facts count and staleness per user
	for _, user := range users {
		userIDStr := user.ID.String()
		stats, err := s.factRepo.GetFactStatsByUser(user.ID)
		if err != nil {
			s.logger.Error("failed to get facts stats for user", "user_id", user.ID, "error", err)
			continue
		}
		for t, count := range stats.CountByType {
			memoryFactsCount.WithLabelValues(userIDStr, t).Set(float64(count))
		}
		memoryStaleness.WithLabelValues(userIDStr).Set(stats.AvgAgeDays)
	}

	// Update topics count per user
	if s.topicRepo != nil {
		for _, user := range users {
			filter := storage.TopicFilter{UserID: user.ID}
			topicResult, err := s.topicRepo.GetTopicsExtended(filter, 1, 0, "", "")
			if err != nil {
				s.logger.Error("failed to get topics count for user", "user_id", user.ID, "error", err)
				continue
			}
			memory.SetTopicsTotal(user.ID, topicResult.TotalCount)
		}
	}

	// Update storage metrics and run cleanup
	if s.maintenanceRepo != nil {
		s.updateStorageMetrics()
		s.runCleanup()
	}
}

// updateStorageMetrics updates database size metrics.
func (s *Server) updateStorageMetrics() {
	// Total DB size
	dbSize, err := s.maintenanceRepo.GetDBSize()
	if err != nil {
		s.logger.Error("failed to get DB size", "error", err)
	} else {
		storage.SetStorageSize(dbSize)
	}

	// Per-table sizes
	tableSizes, err := s.maintenanceRepo.GetTableSizes()
	if err != nil {
		s.logger.Error("failed to get table sizes", "error", err)
	} else {
		for _, ts := range tableSizes {
			storage.SetTableSize(ts.Name, ts.Bytes)
		}
	}
}

// runCleanup performs periodic cleanup of old records.
func (s *Server) runCleanup() {
	// Cleanup fact_history: keep 100 per user
	start := time.Now()
	deleted, err := s.maintenanceRepo.CleanupFactHistory(100)
	duration := time.Since(start).Seconds()
	if err != nil {
		s.logger.Error("failed to cleanup fact_history", "error", err)
	} else {
		storage.RecordCleanupDuration("fact_history", duration)
		if deleted > 0 {
			storage.RecordCleanupDeleted("fact_history", deleted)
			s.logger.Info("cleaned up fact_history", "deleted", deleted, "duration_s", duration)
		}
	}

	// Cleanup agent_logs: rows within the min-age window are always kept,
	// beyond it the newest keep-N per user per agent survive (database.retention).
	start = time.Now()
	retention := &s.cfg.Database.Retention
	deleted, err = s.maintenanceRepo.CleanupAgentLogs(retention.GetAgentLogsKeep(), retention.GetAgentLogsMinAge())
	duration = time.Since(start).Seconds()
	if err != nil {
		s.logger.Error("failed to cleanup agent_logs", "error", err)
	} else {
		storage.RecordCleanupDuration("agent_logs", duration)
		if deleted > 0 {
			storage.RecordCleanupDeleted("agent_logs", deleted)
			s.logger.Info("cleaned up agent_logs", "deleted", deleted, "duration_s", duration)
		}
	}
}

func (s *Server) webhookHandler(w http.ResponseWriter, r *http.Request) {
	// Verify Telegram secret token if configured
	if s.cfg.Telegram.WebhookSecret != "" {
		token := r.Header.Get("X-Telegram-Bot-Api-Secret-Token")
		if token != s.cfg.Telegram.WebhookSecret {
			s.logger.Warn("Webhook request with invalid secret token", "client_ip", getClientIP(r), "user_agent", r.UserAgent())
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
	}

	// Limit request body to 10MB to prevent DoS
	r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)

	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.logger.Error("failed to read request body", "error", err)
		if strings.Contains(err.Error(), "request body too large") {
			http.Error(w, "Request Entity Too Large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	defer r.Body.Close()

	// Acknowledge the update immediately to prevent Telegram from resending it.
	w.WriteHeader(http.StatusOK)

	// Process the update asynchronously with proper shutdown tracking.
	// Use server's context (not request context) so processing continues after handler returns.
	// HandleUpdateAsync uses the bot's WaitGroup to ensure graceful shutdown.
	s.bot.HandleUpdateAsync(s.ctx, json.RawMessage(body), getClientIP(r))
}

func (s *Server) getCommonData(r *http.Request) (ui.PageData, error) {
	users, err := s.userRepo.GetAllUsers()
	if err != nil {
		return ui.PageData{}, err
	}

	var selectedUserID storage.ScopeID
	if idStr := r.URL.Query().Get("user_id"); idStr != "" {
		selectedUserID = storage.ScopeID(idStr)
	}

	// Default to first user if none selected
	if selectedUserID == "" && len(users) > 0 {
		selectedUserID = users[0].ID
	}

	// Mark which scopes are channels (Time O/P/G) so the selector can label them
	// distinctly. IsChannelScope is cached; absent scopeRepo (no resolver) leaves
	// the map empty → everything renders as a user.
	channelScopes := make(map[storage.ScopeID]bool, len(users))
	if s.scopeRepo != nil {
		for _, u := range users {
			if isCh, err := s.scopeRepo.IsChannelScope(u.ID); err == nil && isCh {
				channelScopes[u.ID] = true
			}
		}
	}

	return ui.PageData{
		Users:          users,
		SelectedUserID: selectedUserID,
		ChannelScopes:  channelScopes,
	}, nil
}

func (s *Server) statsHandler(w http.ResponseWriter, r *http.Request) {
	pageData, err := s.getCommonData(r)
	if err != nil {
		s.logger.Error("failed to get common data", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	statsMap, err := s.statsRepo.GetStats()
	if err != nil {
		s.logger.Error("failed to get stats", "error", err)
		http.Error(w, "Failed to get stats", http.StatusInternalServerError)
		return
	}

	// Try cache first
	dashboardStats, ok := s.statsCache.Get(pageData.SelectedUserID)
	if !ok {
		var err error
		dashboardStats, err = s.statsRepo.GetDashboardStats(pageData.SelectedUserID)
		if err != nil {
			s.logger.Error("failed to get dashboard stats", "error", err)
			http.Error(w, "Failed to get dashboard stats", http.StatusInternalServerError)
			return
		}
		s.statsCache.Set(pageData.SelectedUserID, dashboardStats)
	}

	// Convert map to slice for stable sorting
	statsSlice := make([]storage.Stat, 0, len(statsMap))
	for _, stat := range statsMap {
		if pageData.SelectedUserID != "" && stat.UserID != pageData.SelectedUserID {
			continue
		}
		statsSlice = append(statsSlice, stat)
	}

	// Sort by UserID to ensure a consistent order
	sort.Slice(statsSlice, func(i, j int) bool {
		return statsSlice[i].UserID < statsSlice[j].UserID
	})

	// Calculate total stats
	var totalTokens int
	var totalCost float64
	for _, stat := range statsSlice {
		totalTokens += stat.TokensUsed
		totalCost += stat.CostUSD
	}

	data := struct {
		Stats       []storage.Stat
		TotalTokens int
		TotalCost   float64
		Dashboard   *storage.DashboardStats
	}{
		Stats:       statsSlice,
		TotalTokens: totalTokens,
		TotalCost:   totalCost,
		Dashboard:   dashboardStats,
	}

	pageData.Data = data

	if err := s.renderer.Render(w, "stats.html", pageData, ui.GetFuncMap()); err != nil {
		s.logger.Error("failed to render template", "error", err)
		http.Error(w, "Failed to render template", http.StatusInternalServerError)
	}
}

func (s *Server) sessionsHandler(w http.ResponseWriter, r *http.Request) {
	// Handle POST request to force close a session
	if r.Method == http.MethodPost {
		r.Body = http.MaxBytesReader(w, r.Body, 1024)
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Invalid form data", http.StatusBadRequest)
			return
		}
		userIDStr := r.FormValue("user_id")
		var userID = storage.ScopeID(userIDStr)
		if userID == "" {
			http.Error(w, "Invalid user ID", http.StatusBadRequest)
			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()

		processedCount, err := s.bot.ForceCloseSession(ctx, userID)
		if err != nil {
			s.logger.Error("Failed to force close session", "user_id", userID, "error", err)
		} else {
			s.logger.Info("Force closed session via web UI", "user_id", userID, "processed_messages", processedCount)
		}

		// Redirect back to the sessions page
		http.Redirect(w, r, "/ui/debug/sessions", http.StatusSeeOther)
		return
	}

	// GET request - display sessions
	sessions, err := s.bot.GetActiveSessions()
	if err != nil {
		s.logger.Error("failed to get active sessions", "error", err)
		http.Error(w, "Failed to get sessions", http.StatusInternalServerError)
		return
	}

	pageData, err := s.getCommonData(r)
	if err != nil {
		s.logger.Error("failed to get common data", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Build user lookup map from pageData.Users
	userMap := make(map[storage.ScopeID]storage.User)
	for _, u := range pageData.Users {
		userMap[u.ID] = u
	}

	// Get chunk interval for countdown calculation
	chunkInterval := s.cfg.RAG.GetChunkDuration()

	type sessionDisplayData struct {
		UserID          storage.ScopeID
		UserName        string
		MessageCount    int
		FirstMessageISO string // ISO 8601 for JS parsing
		LastMessageISO  string
		ProcessAtISO    string // When session will be auto-processed
		ContextSize     int    // Characters in session
	}

	displaySessions := make([]sessionDisplayData, 0, len(sessions))
	for _, sess := range sessions {
		userName := fmt.Sprintf("User %s", sess.UserID)
		if u, ok := userMap[sess.UserID]; ok {
			switch {
			case pageData.ChannelScopes[sess.UserID] && u.Username != "":
				userName = "# " + u.Username
			case u.FirstName != "":
				userName = u.FirstName
				if u.LastName != "" {
					userName += " " + u.LastName
				}
			case u.Username != "":
				userName = "@" + u.Username
			}
		}

		processAt := sess.LastMessageTime.Add(chunkInterval)

		displaySessions = append(displaySessions, sessionDisplayData{
			UserID:          sess.UserID,
			UserName:        userName,
			MessageCount:    sess.MessageCount,
			FirstMessageISO: sess.FirstMessageTime.UTC().Format(time.RFC3339),
			LastMessageISO:  sess.LastMessageTime.UTC().Format(time.RFC3339),
			ProcessAtISO:    processAt.UTC().Format(time.RFC3339),
			ContextSize:     sess.ContextSize,
		})
	}

	pageData.Data = displaySessions

	if err := s.renderer.Render(w, "sessions.html", pageData, ui.GetFuncMap()); err != nil {
		s.logger.Error("failed to render template", "error", err)
		http.Error(w, "Failed to render template", http.StatusInternalServerError)
	}
}

// sessionsProcessSSEHandler handles SSE streaming of session processing progress.
func (s *Server) sessionsProcessSSEHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	userIDStr := r.URL.Query().Get("user_id")
	var userID = storage.ScopeID(userIDStr)
	if userID == "" {
		http.Error(w, "Invalid user ID", http.StatusBadRequest)
		return
	}

	// Set SSE headers
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("Access-Control-Allow-Origin", "*")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "SSE not supported", http.StatusInternalServerError)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()

	// Create progress callback that sends SSE events
	onProgress := func(event rag.ProgressEvent) {
		data, err := json.Marshal(event)
		if err != nil {
			s.logger.Error("failed to marshal progress event", "error", err)
			return
		}

		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}

	// Process with progress
	stats, err := s.bot.ForceCloseSessionWithProgress(ctx, userID, onProgress)
	if err != nil {
		s.logger.Error("Failed to process session", "user_id", userID, "error", err)
		// Send error event
		errorEvent := rag.ProgressEvent{
			Stage:    "error",
			Complete: true,
			Message:  fmt.Sprintf("Error: %s", err.Error()),
		}
		if stats != nil {
			errorEvent.Stats = stats
		}
		data, _ := json.Marshal(errorEvent)
		fmt.Fprintf(w, "data: %s\n\n", data)
		flusher.Flush()
	}
}

func (s *Server) healthzHandler(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
}

func (s *Server) faviconHandler(w http.ResponseWriter, r *http.Request) {
	data, err := ui.StaticFS.ReadFile("static/favicon.ico")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/x-icon")
	w.Header().Set("Cache-Control", "public, max-age=604800") // 7 days
	if _, err := w.Write(data); err != nil {
		s.logger.Debug("failed to write favicon response", "error", err)
	}
}

func (s *Server) logoHandler(w http.ResponseWriter, r *http.Request) {
	data, err := ui.StaticFS.ReadFile("static/logo.svg")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=604800") // 7 days
	if _, err := w.Write(data); err != nil {
		s.logger.Debug("failed to write logo response", "error", err)
	}
}

func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		// We don't log webhook requests at all
		if path == "/telegram/"+s.bot.API().GetToken() {
			next.ServeHTTP(w, r)
			return
		}

		// Log healthz, metrics, and static assets at debug level (or skip entirely)
		// Other requests at info level
		if path == "/healthz" || path == "/metrics" ||
			strings.HasPrefix(path, "/static/") || path == "/favicon.ico" {
			// Skip logging for static assets to reduce noise
		} else {
			s.logger.Info("Received HTTP request",
				"method", r.Method,
				"path", path,
				"client_ip", getClientIP(r),
				"user_agent", r.UserAgent(),
			)
		}
		next.ServeHTTP(w, r)
	})
}

// isPublicPath lists the routes reachable without dashboard credentials:
// infra probes, Prometheus scraping, transport webhooks (authenticated by
// their secret path), and static assets the browser loads before logging in.
// Everything else — including /ui/ pages and /api/ endpoints — requires
// basic auth, so newly added routes are protected by default.
func isPublicPath(path string) bool {
	switch path {
	case "/healthz", "/metrics", "/favicon.ico":
		return true
	}
	return strings.HasPrefix(path, "/static/") || strings.HasPrefix(path, "/telegram/")
}

func (s *Server) basicAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isPublicPath(r.URL.Path) && s.cfg.Server.Auth.Enabled {
			user, pass, ok := r.BasicAuth()
			userOK := subtle.ConstantTimeCompare([]byte(user), []byte(s.cfg.Server.Auth.Username)) == 1
			passOK := subtle.ConstantTimeCompare([]byte(pass), []byte(s.cfg.Server.Auth.Password)) == 1
			if !ok || !userOK || !passOK {
				w.Header().Set("WWW-Authenticate", `Basic realm="Restricted"`)
				http.Error(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// debugChatHandler handles GET /ui/debug/chat - renders the chat page with message history.
func (s *Server) debugChatHandler(w http.ResponseWriter, r *http.Request) {
	pageData, err := s.getCommonData(r)
	if err != nil {
		s.logger.Error("failed to get common data", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Get recent messages for selected user
	var messages []storage.Message
	if pageData.SelectedUserID != "" {
		messages, err = s.msgRepo.GetUnprocessedMessages(pageData.SelectedUserID)
		if err != nil {
			s.logger.Error("failed to get messages", "error", err)
		}
	}

	data := struct {
		ui.PageData
		Messages []storage.Message
	}{
		PageData: pageData,
		Messages: messages,
	}

	_ = s.renderer.Render(w, "debug_chat.html", data, ui.GetFuncMap())
}

// debugChatSendRequest is the request body for POST /ui/debug/chat/send.
type debugChatSendRequest struct {
	UserID        storage.ScopeID `json:"user_id"`
	Message       string          `json:"message"`
	SaveToHistory bool            `json:"save_to_history"`
}

// debugChatSendResponse is the response body for POST /ui/debug/chat/send.
type debugChatSendResponse struct {
	Response string `json:"response"`
	Timing   struct {
		TotalMs     int64 `json:"total_ms"`
		EmbeddingMs int64 `json:"embedding_ms"`
		SearchMs    int64 `json:"search_ms"`
		LLMMs       int64 `json:"llm_ms"`
	} `json:"timing"`
	Tokens struct {
		Prompt     int `json:"prompt"`
		Completion int `json:"completion"`
	} `json:"tokens"`
	CostUSD float64 `json:"cost_usd"`
	Context struct {
		TopicsMatched int    `json:"topics_matched"`
		FactsInjected int    `json:"facts_injected"`
		Preview       string `json:"preview"`
	} `json:"context"`
	Error string `json:"error,omitempty"`
}

// splitTopicsHandler handles POST /ui/debug/split - triggers splitting of large topics.
func (s *Server) splitTopicsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		UserID         storage.ScopeID `json:"user_id"`
		ThresholdChars int             `json:"threshold_chars"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid JSON: " + err.Error()})
		return
	}

	// user_id=0 means all users

	if req.ThresholdChars == 0 {
		req.ThresholdChars = s.cfg.RAG.GetSplitThreshold()
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Minute)
	defer cancel()

	stats, err := s.rag.SplitLargeTopics(ctx, req.UserID, req.ThresholdChars)
	if err != nil {
		s.logger.Error("SplitLargeTopics failed", "error", err, "user_id", req.UserID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
			"stats": stats,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"stats":   stats,
	})
}

// databaseMaintenanceHandler handles GET /ui/debug/database - renders database maintenance page.
func (s *Server) databaseMaintenanceHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	pageData, err := s.getCommonData(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	data := struct {
		ui.PageData
		DefaultThreshold int
	}{
		PageData:         pageData,
		DefaultThreshold: s.cfg.RAG.GetSplitThreshold(),
	}

	_ = s.renderer.Render(w, "database_maintenance.html", data, ui.GetFuncMap())
}

// databaseHealthHandler handles GET /ui/debug/database/health - returns database health info.
func (s *Server) databaseHealthHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	var userID storage.ScopeID
	if idStr := r.URL.Query().Get("user_id"); idStr != "" {
		userID = storage.ScopeID(idStr)
	}
	// userID=0 means all users

	thresholdChars := 25000
	if t := r.URL.Query().Get("threshold"); t != "" {
		if _, err := fmt.Sscanf(t, "%d", &thresholdChars); err != nil {
			thresholdChars = 25000
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	health, err := s.rag.GetDatabaseHealth(ctx, userID, thresholdChars)
	if err != nil {
		s.logger.Error("GetDatabaseHealth failed", "error", err, "user_id", userID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(health)
}

// databaseRepairHandler handles POST /ui/debug/database/repair - repairs database issues.
func (s *Server) databaseRepairHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		UserID storage.ScopeID `json:"user_id"`
		DryRun bool            `json:"dry_run"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid JSON: " + err.Error()})
		return
	}
	// user_id=0 means all users

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()

	stats, err := s.rag.RepairDatabase(ctx, req.UserID, req.DryRun)
	if err != nil {
		s.logger.Error("RepairDatabase failed", "error", err, "user_id", req.UserID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error":   err.Error(),
			"stats":   stats,
			"dry_run": req.DryRun,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"stats":   stats,
		"dry_run": req.DryRun,
	})
}

// databaseContaminationHandler handles GET /ui/debug/database/contamination - returns cross-user contamination info.
func (s *Server) databaseContaminationHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	var userID storage.ScopeID
	if idStr := r.URL.Query().Get("user_id"); idStr != "" {
		userID = storage.ScopeID(idStr)
	}
	// userID=0 means all users

	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()

	info, err := s.rag.GetContaminationInfo(ctx, userID)
	if err != nil {
		s.logger.Error("GetContaminationInfo failed", "error", err)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// Log contamination count for debugging
	s.logger.Info("Contamination check result", "count", info.TotalContaminated, "user_id", userID)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(info)
}

// databaseContaminationFixHandler handles POST /ui/debug/database/contamination/fix - fixes cross-user contamination.
func (s *Server) databaseContaminationFixHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		UserID storage.ScopeID `json:"user_id"`
		DryRun bool            `json:"dry_run"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid JSON: " + err.Error()})
		return
	}
	// user_id=0 means all users

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()

	stats, err := s.rag.FixContamination(ctx, req.UserID, req.DryRun)
	if err != nil {
		s.logger.Error("FixContamination failed", "error", err, "user_id", req.UserID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error":   err.Error(),
			"stats":   stats,
			"dry_run": req.DryRun,
		})
		return
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"stats":   stats,
		"dry_run": req.DryRun,
	})
}

// databasePurgeHandler handles POST /ui/debug/database/purge - deletes all debug data.
func (s *Server) databasePurgeHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		DryRun bool `json:"dry_run"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Invalid JSON: " + err.Error()})
		return
	}

	if s.maintenanceRepo == nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "Maintenance repository not available"})
		return
	}

	stats := map[string]int64{
		"agent_logs_deleted":   0,
		"fact_history_deleted": 0,
	}

	if req.DryRun {
		// For dry run, count records that would be deleted
		agentLogsCount, err := s.maintenanceRepo.CountAgentLogs()
		if err != nil {
			s.logger.Error("Failed to count agent_logs", "error", err)
		} else {
			stats["agent_logs_deleted"] = agentLogsCount
		}

		factHistoryCount, err := s.maintenanceRepo.CountFactHistory()
		if err != nil {
			s.logger.Error("Failed to count fact_history", "error", err)
		} else {
			stats["fact_history_deleted"] = factHistoryCount
		}
	} else {
		// Actually delete all debug data (minAge 0: no age protection on purge)
		deleted, err := s.maintenanceRepo.CleanupAgentLogs(0, 0)
		if err != nil {
			s.logger.Error("Failed to purge agent_logs", "error", err)
		} else {
			stats["agent_logs_deleted"] = deleted
			s.logger.Info("Purged agent_logs", "deleted", deleted)
		}

		deleted, err = s.maintenanceRepo.CleanupFactHistory(0)
		if err != nil {
			s.logger.Error("Failed to purge fact_history", "error", err)
		} else {
			stats["fact_history_deleted"] = deleted
			s.logger.Info("Purged fact_history", "deleted", deleted)
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"stats":   stats,
		"dry_run": req.DryRun,
	})
}

// debugChatSendHandler handles POST /ui/debug/chat/send - sends a test message and returns metrics.
func (s *Server) debugChatSendHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	var req debugChatSendRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(debugChatSendResponse{Error: "Invalid JSON: " + err.Error()})
		return
	}

	if req.UserID == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(debugChatSendResponse{Error: "user_id is required"})
		return
	}

	if strings.TrimSpace(req.Message) == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(debugChatSendResponse{Error: "message is required"})
		return
	}

	// Call bot's SendTestMessage
	result, err := s.bot.SendTestMessage(r.Context(), req.UserID, req.Message, req.SaveToHistory)
	if err != nil {
		s.logger.Error("SendTestMessage failed", "error", err, "user_id", req.UserID)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(debugChatSendResponse{Error: err.Error()})
		return
	}

	// Build response
	resp := debugChatSendResponse{
		Response: result.Response,
		CostUSD:  result.TotalCost,
	}
	resp.Timing.TotalMs = result.TimingTotal.Milliseconds()
	resp.Timing.EmbeddingMs = result.TimingEmbedding.Milliseconds()
	resp.Timing.SearchMs = result.TimingSearch.Milliseconds()
	resp.Timing.LLMMs = result.TimingLLM.Milliseconds()
	resp.Tokens.Prompt = result.PromptTokens
	resp.Tokens.Completion = result.CompletionTokens
	resp.Context.TopicsMatched = result.TopicsMatched
	resp.Context.FactsInjected = result.FactsInjected
	resp.Context.Preview = result.ContextPreview

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// agentLogHandler returns a handler for displaying agent logs.
// It's a factory function that creates handlers for different agent types.
func (s *Server) agentLogHandler(agentType, agentName, agentIcon, agentDescription string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		pageData, err := s.getCommonData(r)
		if err != nil {
			s.logger.Error("failed to get common data", "error", err)
			http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			return
		}

		if s.agentLogRepo == nil {
			s.logger.Error("agent log repository not configured")
			http.Error(w, "Agent log repository not configured", http.StatusInternalServerError)
			return
		}

		limit := 50
		logs, err := s.agentLogRepo.GetAgentLogs(agentType, pageData.SelectedUserID, limit)
		if err != nil {
			s.logger.Error("failed to get agent logs", "error", err, "agent_type", agentType)
			http.Error(w, "Failed to get agent logs", http.StatusInternalServerError)
			return
		}

		// Clear heavy context data for list view (lazy loading will fetch on demand)
		for i := range logs {
			logs[i].InputContext = ""
			logs[i].OutputContext = ""
			logs[i].ConversationTurns = ""
		}

		data := struct {
			AgentName        string
			AgentIcon        string
			AgentDescription string
			Logs             []storage.AgentLog
		}{
			AgentName:        agentName,
			AgentIcon:        agentIcon,
			AgentDescription: agentDescription,
			Logs:             logs,
		}

		pageData.Data = data

		if err := s.renderer.Render(w, "agent_log.html", pageData, ui.GetFuncMap()); err != nil {
			s.logger.Error("failed to render template", "error", err)
			http.Error(w, "Failed to render template", http.StatusInternalServerError)
		}
	}
}

// agentLogDetailHandler returns a single agent log with full context data.
// Used for lazy loading when user expands a log entry.
func (s *Server) agentLogDetailHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse log ID from URL path: /api/agent-log/{id}
	path := r.URL.Path
	if !strings.HasPrefix(path, "/api/agent-log/") {
		http.Error(w, "Invalid path", http.StatusBadRequest)
		return
	}

	idStr := strings.TrimPrefix(path, "/api/agent-log/")
	idStr = strings.TrimSuffix(idStr, "/")

	var logID int64
	if _, err := fmt.Sscanf(idStr, "%d", &logID); err != nil {
		http.Error(w, "Invalid log ID", http.StatusBadRequest)
		return
	}

	// Get user_id from query (required for access control)
	userIDStr := r.URL.Query().Get("user_id")
	if userIDStr == "" {
		http.Error(w, "Missing user_id", http.StatusBadRequest)
		return
	}

	var userID = storage.ScopeID(userIDStr)
	if userID == "" {
		http.Error(w, "Invalid user_id", http.StatusBadRequest)
		return
	}

	if s.agentLogRepo == nil {
		http.Error(w, "Agent log repository not configured", http.StatusInternalServerError)
		return
	}

	// Fetch full log with context
	log, err := s.agentLogRepo.GetAgentLogFull(r.Context(), logID, userID)
	if err != nil {
		s.logger.Error("failed to get agent log", "log_id", logID, "user_id", userID, "error", err)
		http.Error(w, "Agent log not found", http.StatusNotFound)
		return
	}

	// Return JSON response
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(log); err != nil {
		s.logger.Error("failed to encode agent log", "error", err)
	}
}

// peopleHandler displays the people graph page (v0.5.1)
func (s *Server) peopleHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	pageData, err := s.getCommonData(r)
	if err != nil {
		s.logger.Error("failed to get common page data", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if s.peopleRepo == nil {
		s.logger.Error("people repository not configured")
		http.Error(w, "People repository not configured", http.StatusInternalServerError)
		return
	}

	// Get people for selected user with pagination
	filter := storage.PersonFilter{UserID: pageData.SelectedUserID}
	if circleFilter := r.URL.Query().Get("circle"); circleFilter != "" {
		filter.Circle = circleFilter
	}
	if search := r.URL.Query().Get("search"); search != "" {
		filter.Search = search
	}

	result, err := s.peopleRepo.GetPeopleExtended(filter, 50, 0, "last_seen", "DESC")
	if err != nil {
		s.logger.Error("failed to get people", "error", err, "user_id", pageData.SelectedUserID)
		http.Error(w, "Failed to get people", http.StatusInternalServerError)
		return
	}

	// Count people by circle for stats
	circleCounts := make(map[string]int)
	for _, p := range result.Data {
		circleCounts[p.Circle]++
	}

	data := struct {
		People       []storage.Person
		TotalCount   int
		CircleCounts map[string]int
		FilterCircle string
		SearchQuery  string
	}{
		People:       result.Data,
		TotalCount:   result.TotalCount,
		CircleCounts: circleCounts,
		FilterCircle: filter.Circle,
		SearchQuery:  filter.Search,
	}

	pageData.Data = data

	if err := s.renderer.Render(w, "people.html", pageData, ui.GetFuncMap()); err != nil {
		s.logger.Error("failed to render template", "error", err)
		http.Error(w, "Failed to render template", http.StatusInternalServerError)
	}
}

// projectCardView is one project on the projects page.
type projectCardView struct {
	Project storage.Project
	Entries []storage.ProjectEntry
	Events  []storage.ProjectEvent
}

// projectsHandler displays the selected user's project cards with their
// provenance and change log.
func (s *Server) projectsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	pageData, err := s.getCommonData(r)
	if err != nil {
		s.logger.Error("failed to get common page data", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	if s.projectRepo == nil {
		http.Error(w, "Project repository not configured", http.StatusInternalServerError)
		return
	}

	statuses := []storage.ProjectStatus{storage.ProjectActive, storage.ProjectPaused, storage.ProjectCompleted, storage.ProjectArchived}
	filter := storage.ProjectStatus(r.URL.Query().Get("status"))
	var list []storage.Project
	if pageData.SelectedUserID != "" {
		var listErr error
		if storage.ValidProjectStatus(filter) {
			list, listErr = s.projectRepo.ListProjects(r.Context(), pageData.SelectedUserID, filter)
		} else {
			filter = ""
			list, listErr = s.projectRepo.ListProjects(r.Context(), pageData.SelectedUserID)
		}
		if listErr != nil {
			s.logger.Error("failed to list projects", "error", listErr, "user_id", pageData.SelectedUserID)
			http.Error(w, "Failed to list projects", http.StatusInternalServerError)
			return
		}
	}

	cards := make([]projectCardView, 0, len(list))
	for _, p := range list {
		entries, err := s.projectRepo.GetProjectEntries(r.Context(), pageData.SelectedUserID, p.ID)
		if err != nil {
			s.logger.Error("failed to load project entries", "error", err, "project_id", p.ID)
			http.Error(w, "Failed to load project", http.StatusInternalServerError)
			return
		}
		events, err := s.projectRepo.GetProjectEvents(r.Context(), pageData.SelectedUserID, p.ID, 30)
		if err != nil {
			s.logger.Error("failed to load project events", "error", err, "project_id", p.ID)
			http.Error(w, "Failed to load project", http.StatusInternalServerError)
			return
		}
		cards = append(cards, projectCardView{Project: p, Entries: entries, Events: events})
	}

	pageData.Data = struct {
		Cards        []projectCardView
		Statuses     []storage.ProjectStatus
		FilterStatus storage.ProjectStatus
	}{Cards: cards, Statuses: statuses, FilterStatus: filter}

	if err := s.renderer.Render(w, "projects.html", pageData, ui.GetFuncMap()); err != nil {
		s.logger.Error("failed to render template", "error", err)
		http.Error(w, "Failed to render template", http.StatusInternalServerError)
	}
}

// factsHandler handles GET /ui/debug/facts - displays all facts for a user.
func (s *Server) factsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	pageData, err := s.getCommonData(r)
	if err != nil {
		s.logger.Error("failed to get common page data", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	var facts []storage.Fact
	if pageData.SelectedUserID != "" {
		facts, err = s.factRepo.GetFacts(pageData.SelectedUserID)
		if err != nil {
			s.logger.Error("failed to get facts", "error", err, "user_id", pageData.SelectedUserID)
			http.Error(w, "Failed to get facts", http.StatusInternalServerError)
			return
		}
	}

	pageData.Data = facts

	if err := s.renderer.Render(w, "facts.html", pageData, ui.GetFuncMap()); err != nil {
		s.logger.Error("failed to render template", "error", err)
		http.Error(w, "Failed to render template", http.StatusInternalServerError)
	}
}

// TopicWithMessages extends TopicExtended with loaded messages for UI display.
type TopicWithMessages struct {
	storage.TopicExtended
	Messages []storage.Message
}

// topicsHandler handles GET /ui/debug/topics - displays topics with filtering and pagination.
func (s *Server) topicsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	pageData, err := s.getCommonData(r)
	if err != nil {
		s.logger.Error("failed to get common page data", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	// Parse query parameters
	q := r.URL.Query()
	filter := storage.TopicFilter{
		UserID: pageData.SelectedUserID,
		Search: q.Get("q"),
	}

	// Parse has_facts filter
	if hasFacts := q.Get("has_facts"); hasFacts != "" {
		val := hasFacts == "true"
		filter.HasFacts = &val
	}

	// Parse merged filter
	if merged := q.Get("merged"); merged != "" {
		val := merged == "true"
		filter.IsConsolidated = &val
	}

	// Parse topic_id filter (for direct links from facts page)
	if topicIDStr := q.Get("topic_id"); topicIDStr != "" {
		if topicID, err := strconv.ParseInt(topicIDStr, 10, 64); err == nil {
			filter.TopicID = &topicID
		}
	}

	// Pagination
	page := 1
	if p := q.Get("page"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			page = parsed
		}
	}
	limit := 20
	offset := (page - 1) * limit

	// Sorting
	sortBy := q.Get("sort")
	if sortBy == "" {
		sortBy = "created_at"
	}
	sortDir := q.Get("dir")
	if sortDir == "" {
		sortDir = "DESC"
	}

	// Get topics
	result, err := s.topicRepo.GetTopicsExtended(filter, limit, offset, sortBy, sortDir)
	if err != nil {
		s.logger.Error("failed to get topics", "error", err, "user_id", pageData.SelectedUserID)
		http.Error(w, "Failed to get topics", http.StatusInternalServerError)
		return
	}

	// Load messages for each topic
	ctx := r.Context()
	topics := make([]TopicWithMessages, 0, len(result.Data))
	for _, t := range result.Data {
		msgs, err := s.msgRepo.GetMessagesByTopicID(ctx, t.ID)
		if err != nil {
			s.logger.Error("failed to get messages for topic", "error", err, "topic_id", t.ID)
			msgs = nil // Continue with empty messages
		}
		topics = append(topics, TopicWithMessages{
			TopicExtended: t,
			Messages:      msgs,
		})
	}

	// Calculate pagination
	totalPages := (result.TotalCount + limit - 1) / limit
	if totalPages == 0 {
		totalPages = 1
	}

	data := struct {
		Topics  []TopicWithMessages
		Filter  storage.TopicFilter
		Total   int
		Page    int
		Pages   int
		SortBy  string
		SortDir string
	}{
		Topics:  topics,
		Filter:  filter,
		Total:   result.TotalCount,
		Page:    page,
		Pages:   totalPages,
		SortBy:  sortBy,
		SortDir: sortDir,
	}

	pageData.Data = data

	if err := s.renderer.Render(w, "topics.html", pageData, ui.GetFuncMap()); err != nil {
		s.logger.Error("failed to render template", "error", err)
		http.Error(w, "Failed to render template", http.StatusInternalServerError)
	}
}

// artifactsHandler handles GET /ui/debug/artifacts - displays artifacts with filtering.
func (s *Server) artifactsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	pageData, err := s.getCommonData(r)
	if err != nil {
		s.logger.Error("failed to get common page data", "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	if s.artifactRepo == nil {
		s.logger.Error("artifact repository not configured")
		http.Error(w, "Artifact repository not configured", http.StatusInternalServerError)
		return
	}

	// Parse query parameters
	q := r.URL.Query()
	filter := storage.ArtifactFilter{
		UserID:   pageData.SelectedUserID,
		State:    q.Get("state"),
		FileType: q.Get("type"),
	}

	// Pagination
	page := 1
	if p := q.Get("page"); p != "" {
		if parsed, err := strconv.Atoi(p); err == nil && parsed > 0 {
			page = parsed
		}
	}
	limit := 20
	offset := (page - 1) * limit

	// Get artifacts
	artifacts, total, err := s.artifactRepo.GetArtifacts(filter, limit, offset)
	if err != nil {
		s.logger.Error("failed to get artifacts", "error", err, "user_id", pageData.SelectedUserID)
		http.Error(w, "Failed to get artifacts", http.StatusInternalServerError)
		return
	}

	// Calculate pagination
	totalPages := (total + int64(limit) - 1) / int64(limit)
	if totalPages == 0 {
		totalPages = 1
	}

	// Get stats by counting states
	stats := struct {
		Total   int64
		Pending int64
		Ready   int64
		Failed  int64
	}{}

	// Get total count
	allFilter := storage.ArtifactFilter{UserID: pageData.SelectedUserID}
	_, totalCount, _ := s.artifactRepo.GetArtifacts(allFilter, 1, 0)
	stats.Total = totalCount

	// Get counts by state
	pendingFilter := storage.ArtifactFilter{UserID: pageData.SelectedUserID, State: "pending"}
	_, pendingCount, _ := s.artifactRepo.GetArtifacts(pendingFilter, 1, 0)
	stats.Pending = pendingCount

	readyFilter := storage.ArtifactFilter{UserID: pageData.SelectedUserID, State: "ready"}
	_, readyCount, _ := s.artifactRepo.GetArtifacts(readyFilter, 1, 0)
	stats.Ready = readyCount

	failedFilter := storage.ArtifactFilter{UserID: pageData.SelectedUserID, State: "failed"}
	_, failedCount, _ := s.artifactRepo.GetArtifacts(failedFilter, 1, 0)
	stats.Failed = failedCount

	data := struct {
		Artifacts      []storage.Artifact
		Filter         storage.ArtifactFilter
		Total          int64
		Page           int
		Pages          int
		SelectedUserID storage.ScopeID
		Stats          struct {
			Total   int64
			Pending int64
			Ready   int64
			Failed  int64
		}
	}{
		Artifacts:      artifacts,
		Filter:         filter,
		Total:          total,
		Page:           page,
		Pages:          int(totalPages),
		SelectedUserID: pageData.SelectedUserID,
		Stats:          stats,
	}

	pageData.Data = data

	if err := s.renderer.Render(w, "artifacts.html", pageData, ui.GetFuncMap()); err != nil {
		s.logger.Error("failed to render template", "error", err)
		http.Error(w, "Failed to render template", http.StatusInternalServerError)
	}
}

// artifactDownloadHandler handles GET /ui/debug/artifacts/download - downloads an artifact file.
func (s *Server) artifactDownloadHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Parse artifact ID from query
	idStr := r.URL.Query().Get("id")
	if idStr == "" {
		http.Error(w, "Missing artifact ID", http.StatusBadRequest)
		return
	}

	var artifactID int64
	if _, err := fmt.Sscanf(idStr, "%d", &artifactID); err != nil {
		http.Error(w, "Invalid artifact ID", http.StatusBadRequest)
		return
	}

	// Get user_id from query (required for access control)
	userIDStr := r.URL.Query().Get("user_id")
	if userIDStr == "" {
		http.Error(w, "Missing user_id", http.StatusBadRequest)
		return
	}

	var userID = storage.ScopeID(userIDStr)
	if userID == "" {
		http.Error(w, "Invalid user_id", http.StatusBadRequest)
		return
	}

	// Validate user_id is in allowed list (CRIT-5 security fix). Authorize
	// transport-agnostically via the bot: on non-Telegram contours the scope id
	// is derived from that transport's allowlist, not cfg.Bot.AllowedUserIDs.
	if s.bot == nil || !s.bot.IsAllowedScope(userID) {
		s.logger.Warn("artifact download denied: user_id not in allowed list",
			"user_id", userID,
			"artifact_id", artifactID,
		)
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}

	// Get artifact
	artifact, err := s.artifactRepo.GetArtifact(userID, artifactID)
	if err != nil {
		s.logger.Error("failed to get artifact", "artifact_id", artifactID, "user_id", userID, "error", err)
		http.Error(w, "Artifact not found", http.StatusNotFound)
		return
	}
	if artifact == nil {
		http.Error(w, "Artifact not found", http.StatusNotFound)
		return
	}

	// Read the artifact bytes from the configured blob store. The local backend
	// enforces path-traversal containment inside ReadFile (CRIT-4); the S3
	// backend addresses by object key, where traversal does not apply.
	if s.fileStorage == nil {
		s.logger.Error("file storage not configured — cannot serve artifact download", "artifact_id", artifactID)
		http.Error(w, "Server configuration error", http.StatusInternalServerError)
		return
	}
	fileData, err := s.fileStorage.ReadFile(r.Context(), artifact.FilePath)
	if err != nil {
		s.logger.Error("failed to read artifact file", "artifact_id", artifactID, "key", artifact.FilePath, "error", err)
		http.Error(w, "Failed to read file", http.StatusInternalServerError)
		return
	}

	// Determine content type
	contentType := artifact.MimeType
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	// Set headers for download
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", artifact.OriginalName))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(fileData)))

	// Write file data
	if _, err := w.Write(fileData); err != nil { //nolint:gosec // G705: artifact download (Content-Disposition: attachment), not HTML
		s.logger.Error("failed to write file response", "error", err)
	}
}
