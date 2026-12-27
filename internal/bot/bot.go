package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/runixer/laplaced/internal/agent"
	"github.com/runixer/laplaced/internal/agent/laplace"
	"github.com/runixer/laplaced/internal/agentlog"
	"github.com/runixer/laplaced/internal/bot/tools"
	"github.com/runixer/laplaced/internal/calc"
	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/fetch"
	"github.com/runixer/laplaced/internal/files"
	"github.com/runixer/laplaced/internal/i18n"
	"github.com/runixer/laplaced/internal/llm"
	"github.com/runixer/laplaced/internal/projects"
	"github.com/runixer/laplaced/internal/rag"
	"github.com/runixer/laplaced/internal/storage"
	"github.com/runixer/laplaced/internal/telegram"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
)

const (
	telegramMessageLimit = 4096
)

type Bot struct {
	api               telegram.BotAPI
	cfg               *config.Config
	userRepo          storage.UserRepository
	msgRepo           storage.MessageRepository
	exactMsgRepo      storage.ExactMessageRepository
	deliveryRepo      storage.DeliveryRepository
	artifactRefRepo   storage.ArtifactReferenceRepository
	statsRepo         storage.StatsRepository
	factRepo          storage.FactRepository
	factHistoryRepo   storage.FactHistoryRepository
	peopleRepo        storage.PeopleRepository   // v0.5.1: People management
	artifactRepo      storage.ArtifactRepository // v0.6.0: Link artifacts to messages
	flagRepo          storage.FlagRepository     // user-flagged bad replies; nil = disabled
	orClient          llm.Client
	ragService        *rag.Service
	contextService    *agent.ContextService
	laplaceAgent      *laplace.Laplace
	reactorAgent      agent.Agent // decides emoji reactions to user messages; nil = disabled
	downloader        telegram.FileDownloader
	fileProcessor     *files.Processor
	transport         Transport         // output + identity surface (Telegram by default)
	renderer          Renderer          // wire-format renderer for the active transport
	scopeRepo         identityStore     // identity resolution for non-Telegram transports
	principalResolver PrincipalResolver // nil = passthrough (Telegram and resolver-less transports)
	// accessDeniedNotified deduplicates the SSO access-denied notice so a denied
	// sender is told once per process, not on every message. Keyed by native
	// sender id; values are unused (presence = already notified).
	accessDeniedNotified sync.Map
	// botChainDepth counts consecutive bot replies per thread to break LLM-bot
	// ping-pong loops. Keyed by threadKey (conversation + thread root); value is a
	// *int64 bumped atomically. Reset (key deleted) when an authorized human speaks
	// in the thread. Process-local — a restart resets all counters, which is fine
	// for a safety guard (a restart breaks any loop anyway). Like
	// accessDeniedNotified, keys are not otherwise GC'd; only bot-active threads
	// ever get an entry, and a human reply prunes it.
	botChainDepth  sync.Map
	transportOnce  sync.Once // guards lazy Telegram default for struct-literal test bots
	messageGrouper *MessageGrouper
	toolExecutor   *tools.ToolExecutor // v0.6.1: Tool execution
	fileStorage    files.Storage       // v0.8.0: For media-reply path
	logger         *slog.Logger
	translator     *i18n.Translator
	agentLogger    *agentlog.Logger
	wg             sync.WaitGroup
}

func NewBot(logger *slog.Logger, api telegram.BotAPI, cfg *config.Config, userRepo storage.UserRepository, msgRepo storage.MessageRepository, statsRepo storage.StatsRepository, factRepo storage.FactRepository, factHistoryRepo storage.FactHistoryRepository, peopleRepo storage.PeopleRepository, orClient llm.Client, ragService *rag.Service, contextService *agent.ContextService, translator *i18n.Translator) (*Bot, error) {
	botLogger := logger.With("component", "bot")
	downloaderOpts := []telegram.DownloaderOption{telegram.WithMaxDownloadBytes(cfg.Telegram.GetMaxDownloadBytes())}
	if cfg.Telegram.LocalMode {
		downloaderOpts = append(downloaderOpts, telegram.WithLocalFilesDir(cfg.Telegram.GetLocalFilesDir()))
	}
	downloader, err := telegram.NewHTTPFileDownloader(api, cfg.Telegram.GetAPIBaseURL(), cfg.Telegram.ProxyURL, downloaderOpts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create file downloader: %w", err)
	}

	fileProcessor := files.NewProcessor(downloader, translator, cfg.Bot.Language, botLogger)
	fileProcessor.SetMaxFileSize(cfg.Telegram.GetMaxDownloadBytes())
	fileProcessor.SetMaxInlineTextChars(cfg.Artifacts.GetMaxInlineTextChars())
	fileProcessor.SetMinVoiceDurationSec(cfg.Artifacts.MinVoiceDurationSeconds)
	fileProcessor.SetImageInputFormat(cfg.LLM.ImageInputFormat)

	// Create tool executor
	toolExecutor := tools.NewToolExecutor(orClient, factRepo, factHistoryRepo, cfg, botLogger)
	toolExecutor.SetPeopleRepository(peopleRepo)
	toolExecutor.SetRAGService(ragService)
	toolExecutor.SetUserRepository(userRepo)
	toolExecutor.SetMessageRepository(msgRepo)
	toolExecutor.SetTranslator(translator)

	b := &Bot{
		api:             api,
		cfg:             cfg,
		userRepo:        userRepo,
		msgRepo:         msgRepo,
		statsRepo:       statsRepo,
		factRepo:        factRepo,
		factHistoryRepo: factHistoryRepo,
		peopleRepo:      peopleRepo,
		orClient:        orClient,
		ragService:      ragService,
		contextService:  contextService,
		downloader:      downloader,
		fileProcessor:   fileProcessor,
		toolExecutor:    toolExecutor,
		logger:          botLogger,
		translator:      translator,
	}
	exactRepo, ok := msgRepo.(storage.ExactMessageRepository)
	if !ok {
		return nil, errors.New("message repository does not support exact transport-message persistence")
	}
	b.exactMsgRepo = exactRepo
	deliveryRepo, ok := msgRepo.(storage.DeliveryRepository)
	if !ok {
		return nil, errors.New("message repository does not support the outbound delivery ledger")
	}
	b.deliveryRepo = deliveryRepo
	artifactRefRepo, ok := msgRepo.(storage.ArtifactReferenceRepository)
	if !ok {
		return nil, errors.New("message repository does not support artifact delivery references")
	}
	b.artifactRefRepo = artifactRefRepo

	// Default transport is Telegram. main.go swaps in the
	// Mattermost/Time transport+renderer via SetTransport when transport=time.
	b.transport = NewTelegramTransport(api, cfg, translator, botLogger)
	b.renderer = NewTelegramRenderer(botLogger)

	turnWait, err := time.ParseDuration(cfg.Bot.TurnWaitDuration)
	if err != nil {
		return nil, fmt.Errorf("invalid turn_wait_duration: %w", err)
	}

	b.messageGrouper = NewMessageGrouper(b, botLogger, turnWait, b.processMessageGroup)

	// setCommands hits the live Telegram API; skip it for non-Telegram transports
	// (the Time/Mattermost instance has no Telegram token). It only clears the
	// command menu, so a failure is logged, not fatal: a self-hosted Bot API
	// that is still connecting after a restart can time out on it for a long
	// while, and a fatal error kept the whole bot, background jobs included,
	// in a restart loop.
	if cfg.Transport != transportMattermost {
		if err := b.setCommands(); err != nil {
			botLogger.Warn("failed to clear bot commands", "error", err)
		}
	}

	// Warn if no users are allowed - bot will reject all messages
	if len(cfg.Bot.AllowedUserIDs) == 0 {
		botLogger.Warn("allowed_user_ids is empty - bot will reject ALL messages. Add user IDs to allow access.")
	}

	return b, nil
}

// SetAgentLogger sets the agent logger for debug logging
func (b *Bot) SetAgentLogger(logger *agentlog.Logger) {
	b.agentLogger = logger
	b.toolExecutor.SetAgentLogger(logger)
}

// SetProjectService wires project cards into the manage_project tool.
func (b *Bot) SetProjectService(svc *projects.Service) {
	b.toolExecutor.SetProjectService(svc)
}

// SetLaplaceAgent sets the Laplace chat agent
func (b *Bot) SetLaplaceAgent(agent *laplace.Laplace) {
	b.laplaceAgent = agent
}

// SetReactorAgent sets the reactor agent that decides emoji reactions.
func (b *Bot) SetReactorAgent(a agent.Agent) {
	b.reactorAgent = a
}

// SetFlagRepo wires the repository for user-flagged bad replies. When unset,
// inbound reactions are still received but no flag is recorded.
func (b *Bot) SetFlagRepo(repo storage.FlagRepository) {
	b.flagRepo = repo
}

// SetFileHandler sets the optional file handler for artifact saving
func (b *Bot) SetFileHandler(handler files.FileSaver) {
	b.fileProcessor.SetFileHandler(handler)
}

// SetArtifactRepo sets the artifact repository for linking artifacts to messages
func (b *Bot) SetArtifactRepo(repo storage.ArtifactRepository) {
	b.artifactRepo = repo
	if b.toolExecutor != nil {
		b.toolExecutor.SetArtifactRepository(repo)
	}
}

// SetImageGenerator wires the image-generation agent so the generate_image
// tool becomes operational. No-op if the agent is nil — the tool simply
// returns a "not configured" error to the LLM.
func (b *Bot) SetImageGenerator(gen tools.ImageGenerator) {
	if b.toolExecutor != nil {
		b.toolExecutor.SetImageGenerator(gen)
	}
}

// SetVideoGenerator wires the video-generation agent so the generate_video
// tool becomes operational.
func (b *Bot) SetVideoGenerator(gen tools.VideoGenerator) {
	if b.toolExecutor != nil {
		b.toolExecutor.SetVideoGenerator(gen)
	}
}

// SetFetcher wires the web-page fetcher so the read_url tool becomes
// operational. Unwired, the tool tells the LLM page reading is unavailable.
func (b *Bot) SetFetcher(f fetch.Fetcher) {
	if b.toolExecutor != nil {
		b.toolExecutor.SetFetcher(f)
	}
}

// SetCalcRunner wires the calculator worker runner (nil when the
// calculate tool is not configured or its self-test failed).
func (b *Bot) SetCalcRunner(r *calc.Runner) {
	if b.toolExecutor != nil {
		b.toolExecutor.SetCalcRunner(r)
	}
}

// IsAllowedScope reports whether a scope id (the partition key used in the web
// UI and storage) belongs to an allowlisted user on ANY transport. The download
// handler uses it to authorize artifact access transport-agnostically: scope ids
// are derived as PassthroughScopeID(transport, nativeID), so we re-derive the
// allowed set from each transport's own allowlist rather than assuming Telegram.
//
// NOTE: valid while scopes are pure passthrough(transport, native). Once a
// principal resolver remaps scopes (Variant C), this must consult the scope/
// principal store instead of the config-derived set.
func (b *Bot) IsAllowedScope(scopeID storage.ScopeID) bool {
	for _, id := range b.cfg.Bot.AllowedUserIDs {
		if storage.PassthroughScopeID(transportTelegram, strconv.FormatInt(id, 10)) == scopeID {
			return true
		}
	}
	for _, id := range b.cfg.Mattermost.AllowedUserIDs {
		if storage.PassthroughScopeID(transportMattermost, id) == scopeID {
			return true
		}
	}
	return false
}

// SetFileStorage wires the artifact blob store used by the generate_image
// tool to persist output PNGs and by the media-reply path to read them.
func (b *Bot) SetFileStorage(fs files.Storage) {
	b.fileStorage = fs
	if b.toolExecutor != nil {
		b.toolExecutor.SetFileStorage(fs)
	}
}

// SetFileProcessor replaces the file processor (for testing).
func (b *Bot) SetFileProcessor(processor *files.Processor) {
	b.fileProcessor = processor
}

// setCommandsTimeout bounds the startup setMyCommands call, which would
// otherwise wait for the HTTP client's much longer timeout.
const setCommandsTimeout = 10 * time.Second

func (b *Bot) setCommands() error {
	// Clear commands menu
	req := telegram.SetMyCommandsRequest{
		Commands: []telegram.BotCommand{},
	}
	ctx, cancel := context.WithTimeout(context.Background(), setCommandsTimeout)
	defer cancel()
	return b.api.SetMyCommands(ctx, req)
}

func (b *Bot) API() telegram.BotAPI {
	return b.api
}

// GetActiveSessions returns information about active sessions (unprocessed messages) for all users.
func (b *Bot) GetActiveSessions() ([]rag.ActiveSessionInfo, error) {
	return b.ragService.GetActiveSessions()
}

// ForceCloseSession immediately processes unprocessed messages for a user into topics.
func (b *Bot) ForceCloseSession(ctx context.Context, userID storage.ScopeID) (int, error) {
	return b.ragService.ForceProcessUser(ctx, userID)
}

// ForceCloseSessionWithProgress immediately processes unprocessed messages with progress reporting.
func (b *Bot) ForceCloseSessionWithProgress(ctx context.Context, userID storage.ScopeID, onProgress rag.ProgressCallback) (*rag.ProcessingStats, error) {
	return b.ragService.ForceProcessUserWithProgress(ctx, userID, onProgress)
}

func (b *Bot) SetWebhook(webhookURL, secretToken string) error {
	req := telegram.SetWebhookRequest{
		URL:            webhookURL,
		SecretToken:    secretToken,
		AllowedUpdates: telegram.AllowedUpdateTypes(),
	}
	if webhookURL != "" {
		// One connection delivers updates in order, as long polling does;
		// the default of 40 lets a burst of messages arrive reordered.
		req.MaxConnections = 1
	}
	return b.api.SetWebhook(context.Background(), req)
}

func (b *Bot) Stop() {
	b.logger.Info("Stopping bot...")

	// First, stop the message grouper to prevent new processing
	b.messageGrouper.Stop()

	// Then wait for active handlers to finish
	b.logger.Info("Waiting for active bot handlers to finish...")
	b.wg.Wait()
	b.logger.Info("Bot stopped.")
}

func (b *Bot) HandleUpdate(ctx context.Context, rawUpdate json.RawMessage, remoteAddr string) {
	var update telegram.Update
	if err := json.Unmarshal(rawUpdate, &update); err != nil {
		b.logger.Error("failed to unmarshal update", "error", err, "remote_addr", remoteAddr)
		return
	}
	b.ProcessUpdate(ctx, &update, remoteAddr)
}

// HandleUpdateAsync starts processing a raw update in a goroutine.
// It properly handles WaitGroup to ensure graceful shutdown.
// Used by webhook handler.
func (b *Bot) HandleUpdateAsync(ctx context.Context, rawUpdate json.RawMessage, remoteAddr string) {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.HandleUpdate(ctx, rawUpdate, remoteAddr)
	}()
}

// ProcessUpdateAsync starts processing an update in a goroutine.
// It properly handles WaitGroup to ensure graceful shutdown.
func (b *Bot) ProcessUpdateAsync(ctx context.Context, update *telegram.Update, source string) {
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		b.ProcessUpdate(ctx, update, source)
	}()
}

func (b *Bot) ProcessUpdate(ctx context.Context, update *telegram.Update, source string) {
	if update.MessageReaction != nil {
		outcome := ingressDispositionProcessable
		if update.MessageReaction.User == nil || update.MessageReaction.Chat == nil {
			outcome = ingressDispositionInvalid
		}
		recordIncomingUpdate("reaction", outcome)
		b.HandleReaction(incomingReactionFromTelegram(update.MessageReaction))
		return
	}
	if update.Message == nil {
		recordIncomingUpdate("other", ingressDispositionUnsupported)
		return
	}

	_, ingressSpan := otel.Tracer("github.com/runixer/laplaced/internal/bot").Start(ctx, "bot.ingressUpdate")
	defer ingressSpan.End()
	ingressSpan.SetAttributes(attribute.Int("telegram.update_id", update.UpdateID))

	msg := update.Message
	// Telegram normally supplies both fields for user messages, but updates are
	// external input and rich-message decoding deliberately tolerates malformed
	// payloads. Guard the identity fields before any dereference so an invalid
	// update is dropped instead of taking down the polling/webhook worker.
	if msg.From == nil || msg.Chat == nil {
		recordIncomingUpdate("other", ingressDispositionInvalid)
		ingressSpan.SetAttributes(
			attribute.String("telegram.inbound.format", "message"),
			attribute.String("telegram.inbound.disposition", ingressDispositionInvalid),
		)
		b.logger.Warn("dropping Telegram message without sender or chat",
			"update_id", update.UpdateID,
			"has_from", msg.From != nil,
			"has_chat", msg.Chat != nil,
			"source", source,
		)
		return
	}
	user := msg.From
	userID := user.ID
	scope := storage.PassthroughScopeID(transportTelegram, strconv.FormatInt(userID, 10))

	// Enrich the logger with user information
	logAttrs := []any{
		"update_id", update.UpdateID,
		"user_id", userID,
		"username", user.Username,
		"first_name", user.FirstName,
		"last_name", user.LastName,
		"source", source,
	}
	ctxLogger := b.logger.With(logAttrs...)
	ctxLogger.Debug("Received message")

	// Update user info in storage
	if err := b.userRepo.UpsertUser(storage.User{
		ID:        scope,
		Username:  user.Username,
		FirstName: user.FirstName,
		LastName:  user.LastName,
		LastSeen:  time.Now(),
	}); err != nil {
		ctxLogger.Error("failed to upsert user", "error", err)
	}

	if !b.isAllowed(userID) {
		ctxLogger.Warn("Unauthorized access")
		return
	}

	// Voice and rich messages are grouped with text messages for better context.
	// rich_message is a Message field, not a separate allowed_updates kind.
	if msg.Text != "" || msg.Caption != "" || msg.Photo != nil || msg.Document != nil || msg.Voice != nil || msg.Audio != nil || msg.VideoNote != nil || msg.RichMessage != nil {
		incoming := b.incomingFromTelegram(msg)
		if incoming.Ingress != nil {
			recordIncomingUpdate(incoming.Ingress.Kind, incoming.Ingress.Disposition)
			ingressSpan.SetAttributes(
				attribute.String("telegram.inbound.format", incoming.Ingress.Kind),
				attribute.String("telegram.inbound.disposition", incoming.Ingress.Disposition),
				attribute.Bool("telegram.rich.partial", incoming.Ingress.Disposition == ingressDispositionPartial),
				attribute.Bool("telegram.rich.unknown", incoming.Ingress.Unknown),
				attribute.Int("telegram.rich.blocks", incoming.Ingress.BlockCount),
				attribute.Int("telegram.rich.media", incoming.Ingress.MediaCount),
			)
		} else {
			kind := legacyIncomingKind(msg)
			recordIncomingUpdate(kind, ingressDispositionProcessable)
			ingressSpan.SetAttributes(
				attribute.String("telegram.inbound.format", kind),
				attribute.String("telegram.inbound.disposition", ingressDispositionProcessable),
			)
		}
		b.HandleIncoming(incoming)
		return
	}
	recordIncomingUpdate("other", "unsupported")
	ingressSpan.SetAttributes(
		attribute.String("telegram.inbound.format", "other"),
		attribute.String("telegram.inbound.disposition", ingressDispositionUnsupported),
	)
}

func legacyIncomingKind(msg *telegram.Message) string {
	switch {
	case msg == nil:
		return "other"
	case msg.Text != "":
		return "text"
	case msg.Caption != "":
		return "caption"
	case len(msg.Photo) > 0 || msg.Document != nil || msg.Voice != nil || msg.Audio != nil || msg.VideoNote != nil:
		return "media"
	default:
		return "other"
	}
}

// reactionFlagPreviewLen bounds the reply snippet stored on a flag.
const reactionFlagPreviewLen = 200

// HandleReaction records a flag when an authorized user reacts to one of the
// bot's replies. In a DM Telegram delivers message_reaction for reactions on
// the bot's own messages (verified); a reaction on the user's own message
// produces no update at all. The update does not say whose message it is, so
// we still resolve the reacted message id to a stored assistant reply and
// silently ignore a miss (e.g. a reply predating reply persistence). Only newly-added reactions flag — removals are ignored,
// matching the "any reaction = flag, no un-flag" product decision.
func (b *Bot) HandleReaction(ir IncomingReaction) {
	b.ensureTransport()

	if b.flagRepo == nil {
		return // feature not wired
	}
	added := addedReactions(ir.OldEmojis, ir.NewEmojis)
	if len(added) == 0 {
		return // pure removal, or no emoji reactions — ignore
	}
	if !b.transport.IsAllowed(ir.SenderID) {
		return
	}

	ctx := context.Background()
	ctx, span := otel.Tracer("github.com/runixer/laplaced/internal/bot").Start(ctx, "bot.handleReaction")
	defer span.End()

	scopeID, err := resolveScopeID(ctx, b.scopeRepo, b.principalResolver, b.transport.Kind(), IncomingMessage{
		ConversationID: ir.ConversationID,
		SenderID:       ir.SenderID,
		IsDirect:       ir.IsDirect,
	})
	if err != nil {
		b.logger.Warn("reaction: failed to resolve scope", "error", err, "sender_id", ir.SenderID)
		return
	}

	var reply *storage.Message
	if b.exactMsgRepo != nil {
		reply, err = b.exactMsgRepo.GetReplyByTransportMessage(scopeID, b.transport.Kind(), ir.ConversationID, ir.MessageID)
	} else {
		reply, err = b.msgRepo.GetReplyByTransportID(scopeID, ir.MessageID)
	}
	if err != nil {
		b.logger.Warn("reaction: failed to look up reply", "error", err, "message_id", ir.MessageID)
		return
	}
	var historyID *int64
	var replyTraceID *string
	preview := ""
	switch {
	case reply != nil:
		preview = reply.Content
		if r := []rune(preview); len(r) > reactionFlagPreviewLen {
			preview = string(r[:reactionFlagPreviewLen])
		}
		id := reply.ID
		historyID = &id
		replyTraceID = reply.TraceID
	case b.deliveryRepo != nil:
		// A confirmed prefix may have no history row when a later operation was
		// rejected/unknown, or when the process stopped after Telegram confirmed
		// delivery but before the atomic history transaction. The content-free
		// ledger still proves this exact transport identity belongs to our reply
		// and carries its trace id; record a flag without inventing a preview.
		delivery, lookupErr := b.deliveryRepo.GetOutboundDeliveryByTransportMessage(
			scopeID, b.transport.Kind(), ir.ConversationID, ir.MessageID,
		)
		if lookupErr != nil {
			b.logger.Warn("reaction: failed to look up outbound delivery", "error", lookupErr, "message_id", ir.MessageID)
			return
		}
		if delivery == nil {
			return
		}
		historyID = delivery.HistoryID
		replyTraceID = delivery.TraceID
		span.SetAttributes(attribute.Bool("reaction.resolved_from_delivery_ledger", true))
	default:
		// Reaction on a non-bot or unindexed message (e.g. the user's own or a
		// reply predating both persistence schemes) — nothing to flag.
		return
	}

	span.SetAttributes(
		attribute.String("reaction.message_id", ir.MessageID),
		attribute.Int("reaction.added_count", len(added)),
		attribute.StringSlice("reaction.emoji", added),
	)
	if replyTraceID != nil {
		span.SetAttributes(attribute.String("reaction.reply_trace_id", *replyTraceID))
	}

	for _, emoji := range added {
		if err := b.flagRepo.AddFlag(storage.Flag{
			UserID:       scopeID,
			HistoryID:    historyID,
			MessageID:    ir.MessageID,
			TraceID:      replyTraceID,
			Emoji:        emoji,
			ReplyPreview: preview,
		}); err != nil {
			b.logger.Warn("reaction: failed to store flag", "error", err, "emoji", emoji)
			continue
		}
		RecordResponseFlag(scopeID, emoji)
		b.logger.Info("response flagged",
			"scope_id", scopeID,
			"message_id", ir.MessageID,
			"emoji", emoji,
			"reply_trace_id", traceIDValue(replyTraceID),
		)
	}
}

// addedReactions returns the emoji present in newEmojis but not in oldEmojis —
// i.e. reactions the user just added. Removals are intentionally dropped.
func addedReactions(oldEmojis, newEmojis []string) []string {
	if len(newEmojis) == 0 {
		return nil
	}
	prev := make(map[string]struct{}, len(oldEmojis))
	for _, e := range oldEmojis {
		prev[e] = struct{}{}
	}
	var added []string
	for _, e := range newEmojis {
		if _, seen := prev[e]; !seen {
			added = append(added, e)
		}
	}
	return added
}

func traceIDValue(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// reactionEmojis extracts the emoji tokens from a list of reaction types,
// skipping non-emoji (e.g. custom_emoji) entries.
func reactionEmojis(rs []telegram.ReactionType) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		if r.Type == "emoji" && r.Emoji != "" {
			out = append(out, r.Emoji)
		}
	}
	return out
}

// ensureTransport lazily installs the default Telegram transport+renderer when
// they were not set via NewBot — the case for struct-literal Bots in tests.
// Guarded by sync.Once so it is race-free under concurrent processing. A no-op
// in production, where NewBot (or SetTransport) populates both before any
// message is processed.
func (b *Bot) ensureTransport() {
	b.transportOnce.Do(func() {
		if b.transport == nil {
			b.transport = NewTelegramTransport(b.api, b.cfg, b.translator, b.logger)
		}
		if b.renderer == nil {
			b.renderer = NewTelegramRenderer(b.logger)
		}
	})
}

// HandleIncoming is the transport-neutral ingestion entry: it resolves the
// internal scope id for the message and feeds it to the message grouper. Both
// the Telegram path (ProcessUpdate) and future transports (Mattermost WS loop)
// converge here.
func (b *Bot) HandleIncoming(im IncomingMessage) {
	b.ensureTransport()
	ctx := context.Background()

	// Authorization is needed only when a reply is even possible: every DM, and
	// channel posts that address the bot (mention / reply-to-bot). Pure passive
	// channel chatter is stored as context without an auth check — we don't
	// resolve every participant.
	replyPossible := im.IsDirect || im.Mention || im.ReplyToBot
	authorized := false
	senderIsBot := false
	if replyPossible {
		dec, err := b.authorizeSender(ctx, im)
		if err != nil {
			// Fail closed, but stay silent on a transient lookup error — the sender
			// may well be allowed, and a wrong denial notice is worse than a retry.
			b.logger.Warn("sender authorization failed",
				"transport", b.transport.Kind(), "sender_id", im.SenderID, "error", err)
			return
		}
		senderIsBot = dec.isBot
		switch dec.verdict {
		case verdictDeny:
			b.notifyAccessDenied(ctx, im)
			if im.IsDirect {
				return // DM from a denied sender: nothing is stored or resolved
			}
			// Channel mention from a denied sender: no reply, but fall through so
			// the post is still stored as channel context below.
		case verdictIgnore:
			// A bot that is not on the trusted-bots allowlist: no notice, no reply.
			if im.IsDirect {
				return // bot DM we don't serve: drop entirely
			}
			// Channel: fall through to passive-store the post for context.
		case verdictAllow:
			authorized = true
			if b.principalResolver != nil {
				// Clear any prior denial dedup so a later denial (e.g. the account
				// gets disabled) notifies again instead of staying silent.
				b.accessDeniedNotified.Delete(im.SenderID)
			}
		}
	}

	// Loop guard: bound consecutive bot replies in a thread so two LLM bots can't
	// ping-pong forever. Evaluated only when this message would otherwise reply.
	suppressed := false
	if authorized && shouldReply(im, authorized) {
		key := threadKey(im)
		if senderIsBot {
			if depth := b.incrBotChain(key); depth > int64(b.maxBotChainDepth()) {
				b.logger.Warn("bot reply chain depth exceeded; suppressing reply",
					"transport", b.transport.Kind(), "conversation_id", im.ConversationID,
					"thread_root", im.ThreadRoot, "sender_id", im.SenderID,
					"depth", depth, "limit", b.maxBotChainDepth())
				if im.IsDirect {
					return // bot↔bot DM runaway: drop, nothing to store
				}
				suppressed = true // channel: fall through to passive-store, no reply
			}
		} else {
			// An authorized human spoke — reset the thread's bot reply budget.
			b.resetBotChain(key)
		}
	}

	scopeID, err := resolveScopeID(ctx, b.scopeRepo, b.principalResolver, b.transport.Kind(), im)
	if err != nil {
		b.logger.Error("failed to resolve scope", "error", err, "transport", b.transport.Kind())
		return
	}
	// Non-Telegram transports don't pass through ProcessUpdate's UpsertUser, so
	// register the resolved scope as a user here. Background memory loops
	// enumerate real users (backgroundUserIDs), so a scope absent from the users
	// table would never get topics/facts/artifacts processed.
	if b.transport.Kind() != transportTelegram {
		if err := b.userRepo.UpsertUser(storage.User{ID: scopeID, Username: scopeLabel(im), LastSeen: time.Now()}); err != nil {
			b.logger.Warn("failed to upsert scope user", "scope_id", scopeID, "error", err)
		}
	}

	// Channel scopes (Time O/P/G) listen passively: every participant's post is
	// stored so the conversation is available as context, but the bot only
	// generates a reply when addressed by an authorized sender. DMs — and
	// Telegram, which is always IsDirect — always reply (never passive-store).
	if shouldReply(im, authorized) && !suppressed {
		b.messageGrouper.AddMessage(scopeID, im)
		return
	}
	b.storePassiveChannelMessage(scopeID, im)
}

// defaultMaxBotChainDepth bounds consecutive bot replies in a thread when the
// deployment configures trusted bots but leaves max_bot_chain_depth unset (<= 0).
// A legitimate bot↔bot exchange (alert → summary, plus a short follow-up) sits
// well under this; the cap only catches runaways.
const defaultMaxBotChainDepth = 3

// senderVerdict is authorizeSender's decision for a reply-possible message.
type senderVerdict int

const (
	verdictDeny   senderVerdict = iota // untrusted human → send the access-denied notice
	verdictAllow                       // trusted SSO human or allowlisted bot → proceed
	verdictIgnore                      // a bot that is NOT allowlisted → silently ignore (no notice, no reply)
)

// senderDecision pairs the access verdict with whether the sender is a bot
// account, which the loop guard needs to count bot reply chains.
type senderDecision struct {
	verdict senderVerdict
	isBot   bool // true for any bot account (allowlisted or not)
}

// authorizeSender decides whether the bot may act on a sender's message. In
// simple mode (no principal resolver, e.g. home Telegram) it is the static
// per-transport allowlist, unchanged — an empty allowlist denies everyone
// (fail-closed). In SSO mode (a resolver is wired) access is granted to the
// externally-authenticated senders the resolver trusts; a configured allowlist
// then acts as an optional subset filter (empty = all trusted senders). The
// SSO trust check (IsTrusted) is deliberately looser than principal linkage, so
// a trusted sender with an unlinkable auth_data still gets access (on an
// isolated scope).
//
// Bot accounts are local (auth_service == "") and so fail IsTrusted. When the
// resolver implements botClassifier, a sender rejected by the SSO gate is then
// checked against the trusted-bots allowlist: an allowlisted bot is admitted, a
// non-allowlisted bot is ignored silently (verdictIgnore) rather than sent an
// access-denied notice. Only a non-bot untrusted sender is denied — and only
// there do we invalidate the cached profile (SSO-migration recovery).
func (b *Bot) authorizeSender(ctx context.Context, im IncomingMessage) (senderDecision, error) {
	if b.principalResolver == nil {
		if b.transport.IsAllowed(im.SenderID) {
			return senderDecision{verdict: verdictAllow}, nil
		}
		return senderDecision{verdict: verdictDeny}, nil
	}
	trusted, err := b.principalResolver.IsTrusted(ctx, im.SenderID)
	if err != nil {
		return senderDecision{}, err
	}
	if trusted {
		if b.transport.AllowlistConfigured() && !b.transport.IsAllowed(im.SenderID) {
			return senderDecision{verdict: verdictDeny}, nil
		}
		return senderDecision{verdict: verdictAllow}, nil
	}

	// Not SSO-trusted. Before treating this as a denied human, see whether it is a
	// bot — a cache hit, since IsTrusted just fetched the same profile.
	if bc, ok := b.principalResolver.(botClassifier); ok {
		isBot, allowlisted, err := bc.ClassifyBot(ctx, im.SenderID)
		if err != nil {
			return senderDecision{}, err
		}
		if isBot {
			if allowlisted {
				return senderDecision{verdict: verdictAllow, isBot: true}, nil
			}
			return senderDecision{verdict: verdictIgnore, isBot: true}, nil
		}
	}

	// Untrusted human. The denial may be off a pre-migration profile (auth_service
	// still ""): drop the cached view so the sender's next message re-reads a fresh
	// profile rather than being denied off a stale cache until the TTL lapses.
	if inv, ok := b.principalResolver.(principalCacheInvalidator); ok {
		inv.Invalidate(im.SenderID)
	}
	return senderDecision{verdict: verdictDeny}, nil
}

// threadKey identifies a thread for the bot reply-chain loop guard. ThreadRoot is
// the Mattermost root_id, or the post's own id for a top-level post — so a fresh
// top-level bot mention starts a new chain and a runaway only accumulates within
// one reply thread. The NUL separator avoids id-concatenation collisions.
func threadKey(im IncomingMessage) string {
	return im.ConversationID + "\x00" + im.ThreadRoot
}

// incrBotChain bumps and returns the bot reply-chain depth for a thread.
func (b *Bot) incrBotChain(key string) int64 {
	v, _ := b.botChainDepth.LoadOrStore(key, new(int64))
	return atomic.AddInt64(v.(*int64), 1)
}

// resetBotChain clears the bot reply-chain counter for a thread (an authorized
// human spoke, so the safety budget starts fresh).
func (b *Bot) resetBotChain(key string) { b.botChainDepth.Delete(key) }

// maxBotChainDepth is the configured cap, or the built-in default when unset.
func (b *Bot) maxBotChainDepth() int {
	if pr := b.cfg.Mattermost.PrincipalResolver; pr != nil && pr.MaxBotChainDepth > 0 {
		return pr.MaxBotChainDepth
	}
	return defaultMaxBotChainDepth
}

// notifyAccessDenied tells a denied sender, once per process, that they have no
// access — using the deployment's configured message or a neutral localized
// default. It is a no-op in simple mode (no resolver): home Telegram and
// allowlist-only transports stay silent, as before.
func (b *Bot) notifyAccessDenied(ctx context.Context, im IncomingMessage) {
	if b.principalResolver == nil {
		return
	}
	if _, seen := b.accessDeniedNotified.LoadOrStore(im.SenderID, true); seen {
		return
	}
	msg := ""
	if pr := b.cfg.Mattermost.PrincipalResolver; pr != nil {
		msg = pr.AccessDeniedMessage
	}
	if msg == "" {
		msg = b.translator.Get(b.cfg.Bot.Language, "bot.access_denied")
	}
	if _, err := b.transport.SendText(ctx, OutgoingResponse{
		ConversationID: im.ConversationID,
		Text:           msg,
		ThreadRoot:     im.ThreadRoot,
	}); err != nil {
		b.logger.Warn("failed to send access-denied notice", "sender_id", im.SenderID, "error", err)
	}
}

// shouldReply decides whether an incoming message warrants a generated reply,
// given the caller's authorization verdict for the sender (authorizeSender). A
// DM from an authorized sender always replies — HandleIncoming only reaches here
// for a DM after authorization passed. In a channel the bot replies only when
// addressed by an authorized sender: an @mention, or a reply that quotes one of
// the bot's own messages. A plain post in a thread the bot merely spoke in does
// NOT qualify — Mattermost threads are flat, so "reply to the bot" is detected
// via the post's quote (ReplyToBot), not by thread membership. Other channel
// posts are stored passively for context.
func shouldReply(im IncomingMessage, senderAuthorized bool) bool {
	if im.IsDirect {
		return true
	}
	return senderAuthorized && (im.Mention || im.ReplyToBot)
}

// storePassiveChannelMessage records a channel post the bot is not replying to,
// attributing the author, so the surrounding conversation is available as
// context (and to background topic/fact extraction) when the bot is later
// mentioned. Text-only: attachments on passive posts are not run through the
// artifact pipeline — only reply-triggering messages take that path.
func (b *Bot) storePassiveChannelMessage(scopeID storage.ScopeID, im IncomingMessage) {
	content := b.incomingContent(im)
	if content == "" {
		return
	}
	// Passive posts skip the LLM turn entirely, so the injection gate in
	// processMessageGroup never sees them — check here before persisting.
	if DetectAssistantInjection(content) ||
		DetectAssistantInjection(incomingInjectionDetectionText([]IncomingMessage{im})) {
		b.logger.Warn("assistant-instruction injection in passive channel post, not persisted",
			"scope_id", scopeID, "sender", im.SenderDisplay)
		return
	}
	msg := storage.Message{
		Role:           "user",
		Content:        content,
		Author:         strPtrOrNil(im.SenderDisplay),
		MessageID:      strPtrOrNil(im.MessageID),
		ConversationID: strPtrOrNil(im.ConversationID),
		ThreadRoot:     strPtrOrNil(im.ThreadRoot),
	}
	if err := b.msgRepo.AddMessageToHistory(scopeID, msg); err != nil {
		b.logger.Error("failed to store passive channel message", "scope_id", scopeID, "error", err)
	}
	b.upsertChannelParticipant(scopeID, im)
}

// upsertChannelParticipant records the sender of a channel message as a Person
// within the channel scope, keyed by the transport-neutral external id
// (transport, sender id). Participants accrue into the People graph and feed
// context/@mention resolution. No-op for DMs (the scope is the person) and when
// the people repo is absent. Failures are logged, never fatal.
func (b *Bot) upsertChannelParticipant(scopeID storage.ScopeID, im IncomingMessage) {
	if b.peopleRepo == nil || im.IsDirect || im.SenderID == "" {
		return
	}
	kind := b.transport.Kind()
	existing, err := b.peopleRepo.FindPersonByExternalID(scopeID, kind, im.SenderID)
	if err != nil {
		b.logger.Warn("channel participant lookup failed", "scope_id", scopeID, "error", err)
		return
	}
	now := time.Now()
	if existing != nil {
		existing.LastSeen = now
		existing.MentionCount++
		if err := b.peopleRepo.UpdatePerson(*existing); err != nil {
			b.logger.Warn("failed to touch channel participant", "person_id", existing.ID, "error", err)
		}
		return
	}
	name := im.SenderDisplay
	if name == "" {
		name = im.SenderID
	}
	transport, externalID := kind, im.SenderID
	// A recorded channel participant is, by definition, someone who posts in the
	// channel — an insider. Default them to Work_Inner; Other is reserved for
	// external people the archivist adds when participants merely mention them.
	if _, err := b.peopleRepo.AddPerson(storage.Person{
		UserID:            scopeID,
		DisplayName:       name,
		Circle:            storage.CircleWorkInner,
		ExternalTransport: &transport,
		ExternalID:        &externalID,
		FirstSeen:         now,
		LastSeen:          now,
		MentionCount:      1,
	}); err != nil {
		b.logger.Warn("failed to create channel participant", "scope_id", scopeID, "external_id", im.SenderID, "error", err)
	}
}

// SetTransport swaps the output/identity transport (used to install the
// Mattermost/Time transport for the work instance).
func (b *Bot) SetTransport(t Transport) { b.transport = t }

// SetRenderer swaps the wire-format renderer to match the active transport.
func (b *Bot) SetRenderer(r Renderer) { b.renderer = r }

// SetScopeRepository wires the identity store (scope/identity map + principal &
// channel get-or-create), required for non-Telegram transports.
func (b *Bot) SetScopeRepository(repo identityStore) { b.scopeRepo = repo }

// SetPrincipalResolver wires principal identity resolution for the active
// transport's DMs. Leaving it nil keeps the passthrough behavior
// (Telegram, and any transport that hasn't opted into principal resolution).
func (b *Bot) SetPrincipalResolver(r PrincipalResolver) { b.principalResolver = r }

func (b *Bot) isAllowed(userID int64) bool {
	for _, id := range b.cfg.Bot.AllowedUserIDs {
		if id == userID {
			return true
		}
	}
	return false
}

// intPtrOrNil returns a pointer to int if the value != 0, otherwise nil.
// This is needed for omitempty to work correctly in JSON - the Telegram API
// interprets message_thread_id: 0 as an attempt to send to a topic with ID=0,
// which does not exist, causing an "invalid topic identifier" error.
func intPtrOrNil(v int) *int {
	if v == 0 {
		return nil
	}
	return &v
}

func (b *Bot) sendTypingActionLoop(ctx context.Context, conversationID string) {
	b.ensureTransport()
	// Use detached context with timeout for typing requests. This prevents
	// "context canceled" errors when the parent context is canceled while an
	// HTTP request is in progress. The typing indicator is automatically
	// cleared by the transport when the bot sends a message, so we don't need
	// to explicitly cancel ongoing requests.
	const actionTimeout = 5 * time.Second

	sendTyping := func() {
		actionCtx, cancel := context.WithTimeout(context.Background(), actionTimeout)
		defer cancel()
		if err := b.transport.SendTyping(actionCtx, conversationID); err != nil {
			b.logger.Warn("failed to send typing action", "error", err)
		}
	}

	sendTyping()

	ticker := time.NewTicker(4 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			sendTyping()
		}
	}
}

func (b *Bot) sendResponses(ctx context.Context, chatID int64, responses []telegram.SendMessageRequest, logger *slog.Logger) (bool, int) {
	attempts := 0
	for i, resp := range responses {
		// Safety net: skip empty or whitespace-only messages to avoid Telegram API errors
		if strings.TrimSpace(resp.Text) == "" {
			logger.Warn("skipping empty response message", "chunk_index", i)
			continue
		}

		logger.Debug("Sending response to user", "chunk_index", i, "parse_mode", resp.ParseMode)

		attempts++
		sent, err := b.api.SendMessage(ctx, resp)
		if err == nil {
			if sent == nil || sent.MessageID <= 0 {
				logger.Error("sendMessage returned no stable message id", "chunk_index", i)
				return false, attempts
			}
			continue
		}
		if err != nil {
			logger.Error("failed to send message", "error", err, "chunk_index", i)

			var apiErr *telegram.APIError
			if !errors.As(err, &apiErr) || apiErr.Code < 400 || apiErr.Code >= 500 {
				// The request may have reached Telegram. Do not create a duplicate
				// logical response through a plain-text retry or generic follow-up.
				return false, attempts
			}

			// A Bot API response is a confirmed rejection, so a bounded recovery
			// attempt cannot duplicate the rejected message.
			retryCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)

			if strings.Contains(strings.ToLower(apiErr.Description), "can't parse entities") {
				logger.Warn("retrying to send message without MarkdownV2 due to parsing error")
				resp.ParseMode = ""
				attempts++
				retrySent, sendErr := b.api.SendMessage(retryCtx, resp)
				if sendErr != nil {
					logger.Error("failed to send raw text message", "error", sendErr)
					var retryAPIError *telegram.APIError
					if errors.As(sendErr, &retryAPIError) && retryAPIError.Code >= 400 && retryAPIError.Code < 500 {
						errorMsg := telegram.SendMessageRequest{ChatID: chatID, Text: b.translator.Get(b.cfg.Bot.Language, "bot.generic_error")}
						attempts++
						if _, finalErr := b.api.SendMessage(retryCtx, errorMsg); finalErr != nil {
							logger.Error("failed to send generic error message", "error", finalErr)
						}
					}
					cancel()
					return false, attempts
				}
				if retrySent == nil || retrySent.MessageID <= 0 {
					logger.Error("plain-text sendMessage returned no stable message id")
					cancel()
					return false, attempts
				}
				cancel()
			} else {
				errorMsg := telegram.SendMessageRequest{ChatID: chatID, Text: b.translator.Get(b.cfg.Bot.Language, "bot.generic_error")}
				attempts++
				if _, sendErr := b.api.SendMessage(retryCtx, errorMsg); sendErr != nil {
					logger.Error("failed to send generic error message", "error", sendErr)
				}
				cancel()
				return false, attempts
			}
		}
	}
	return true, attempts
}

func (b *Bot) getTieredCost(promptTokens, completionTokens int, logger *slog.Logger) float64 {
	tiers := b.cfg.LLM.PriceTiers
	if len(tiers) == 0 {
		logger.Warn("no price tiers configured in config.yaml")
		return 0.0
	}

	// Sort tiers by UpToTokens ascending
	sort.Slice(tiers, func(i, j int) bool {
		return tiers[i].UpToTokens < tiers[j].UpToTokens
	})

	var selectedTier config.PriceTier
	found := false
	for _, tier := range tiers {
		if promptTokens <= tier.UpToTokens {
			selectedTier = tier
			found = true
			break
		}
	}

	// If promptTokens is larger than the largest tier, use the largest tier
	if !found {
		selectedTier = tiers[len(tiers)-1]
	}

	logger.Debug("selected price tier",
		"prompt_tokens", promptTokens,
		"tier_up_to", selectedTier.UpToTokens,
		"prompt_cost_per_mil", selectedTier.PromptCost,
		"completion_cost_per_mil", selectedTier.CompletionCost,
	)

	promptCost := (float64(promptTokens) / 1_000_000) * selectedTier.PromptCost
	completionCost := (float64(completionTokens) / 1_000_000) * selectedTier.CompletionCost
	totalCost := promptCost + completionCost + b.cfg.LLM.RequestCost

	return totalCost
}

// SendTestMessage sends a test message through the bot pipeline without Telegram.
// It returns detailed metrics for debugging purposes.
func (b *Bot) SendTestMessage(ctx context.Context, userID storage.ScopeID, text string, saveToHistory bool) (*rag.TestMessageResult, error) {
	startTotal := time.Now()
	logger := b.logger.With("user_id", userID, "test_message", true)

	result := &rag.TestMessageResult{}

	if b.laplaceAgent == nil {
		return nil, fmt.Errorf("laplace agent not configured")
	}

	// Save user message to history if requested
	if saveToHistory {
		if err := b.msgRepo.AddMessageToHistory(userID, storage.Message{Role: "user", Content: text, DoNotStore: b.privacyModeEnabled(userID, logger)}); err != nil {
			logger.Error("failed to add message to history", "error", err)
			return nil, fmt.Errorf("failed to save message: %w", err)
		}
	}

	// Load SharedContext
	if b.contextService != nil {
		shared := b.contextService.Load(ctx, userID)
		ctx = agent.WithContext(ctx, shared)
	}

	// Build request
	currentUserMessageContent := []interface{}{
		llm.TextPart{Type: "text", Text: text},
	}
	req := &laplace.Request{
		UserID:              userID,
		HistoryContent:      text,
		RawQuery:            text,
		CurrentMessageParts: currentUserMessageContent,
	}

	// Create tool handler
	toolHandler := b.newBotToolHandler(userID, logger)

	// Execute via Laplace agent
	resp, err := b.laplaceAgent.Execute(ctx, req, toolHandler)
	if err != nil {
		// Fatal error (not a partial execution failure)
		return nil, fmt.Errorf("laplace execution failed: %w", err)
	}

	// Check for partial execution error (e.g., max retries reached)
	if resp.Error != nil {
		// Log partial execution for debugging
		var cost float64
		if resp.TotalCost != nil {
			cost = *resp.TotalCost
		}
		b.laplaceAgent.LogExecution(ctx, userID, resp, cost)

		return nil, fmt.Errorf("laplace execution failed: %w", resp.Error)
	}
	// The test endpoint returns model-authored prose just like a transport and
	// may optionally persist it. Keep raw artifact IDs only in resp.Messages for
	// tool-context diagnostics; never expose or store them as assistant prose.
	resp.Content = scrubModelArtifactReferences(resp.Content)

	// Extract timing breakdown from RAG info
	if resp.RAGInfo != nil {
		result.RAGDebugInfo = resp.RAGInfo
		finalContext := resp.RAGInfo.FinalContext
		if finalContext == nil {
			finalContext = resp.RAGInfo.Results
		}
		result.TopicsMatched = len(finalContext)

		for _, topicRes := range finalContext {
			result.FactsInjected += len(topicRes.Messages)
		}
	}

	// Estimate embedding and search time (rough)
	result.TimingEmbedding = resp.LLMDuration / 10
	result.TimingSearch = resp.LLMDuration / 10

	// Generate context preview
	if len(resp.Messages) > 0 {
		contextBytes, _ := json.Marshal(resp.Messages)
		preview := string(contextBytes)
		if r := []rune(preview); len(r) > 500 {
			preview = string(r[:500]) + "..."
		}
		result.ContextPreview = preview
	}

	result.TimingLLM = resp.LLMDuration
	result.Response = resp.Content
	result.PromptTokens = resp.PromptTokens
	result.CompletionTokens = resp.CompletionTokens
	result.TotalCost = b.turnCost(resp, logger)
	result.SystemPromptTokensEstimated = resp.TokenEstimates.SystemPrompt
	result.MemoryContextTokensEstimated = resp.TokenEstimates.MemoryContext
	result.FinalContextTokensEstimated = resp.TokenEstimates.FinalTotal
	result.TimingTotal = time.Since(startTotal)

	// Save assistant response to history if requested
	if saveToHistory {
		if err := b.msgRepo.AddMessageToHistory(userID, storage.Message{Role: "assistant", Content: resp.Content, DoNotStore: b.privacyModeEnabled(userID, logger)}); err != nil {
			logger.Error("failed to add assistant message to history", "error", err)
		}
		b.recordTurnStats(ctx, userID, resp, result.TotalCost, logger)
	}

	return result, nil
}

// botToolHandler implements laplace.ToolHandler for Bot.
type botToolHandler struct {
	bot    *Bot
	userID storage.ScopeID
	logger *slog.Logger
	// calc is created with the handler, not lazily: generate_image calls run
	// in parallel goroutines through ExecuteToolCall, and a lazy write would
	// race with them. The handler lives for exactly one reply.
	calc *calc.Session
}

// newBotToolHandler creates a new tool handler for the given user.
// Ctx and per-call context data arrive via the laplace.ToolHandler interface.
func (b *Bot) newBotToolHandler(userID storage.ScopeID, logger *slog.Logger) *botToolHandler {
	return &botToolHandler{
		bot:    b,
		userID: userID,
		logger: logger,
		calc:   b.toolExecutor.NewCalcSession(),
	}
}

// ExecuteToolCall implements laplace.ToolHandler.
func (h *botToolHandler) ExecuteToolCall(ctx context.Context, tcc laplace.ToolCallContext, toolName, arguments string) (*laplace.ToolResult, error) {
	cc := tools.CallContext{
		UserID:                    h.userID,
		CurrentMessageImages:      tcc.CurrentMessageImages,
		Iteration:                 tcc.Iteration,
		ArtifactDeliveryEnabled:   tcc.ArtifactDeliveryEnabled,
		TrustedArtifactIDs:        tcc.TrustedArtifactIDs,
		GeneratedInputArtifactIDs: tcc.GeneratedInputArtifactIDs,
		ChatModel:                 tcc.ChatModel,
		Calc:                      h.calc,
	}
	result, err := h.bot.toolExecutor.ExecuteToolCall(ctx, cc, toolName, arguments)
	if err != nil {
		return nil, err
	}
	return &laplace.ToolResult{
		Content:              result.Content,
		GeneratedArtifactIDs: result.GeneratedArtifactIDs,
		GeneratedArtifacts:   result.GeneratedArtifacts,
		SelectedArtifacts:    result.SelectedArtifacts,
		Citations:            result.Citations,
		Rejected:             result.Rejected,
	}, nil
}
