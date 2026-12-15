//go:build integration

package storage

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"os"
	"testing"
	"time"

	"github.com/runixer/laplaced/internal/artifactdelivery"
)

// Postgres integration tests. Skipped unless LAPLACED_TEST_PG_DSN is set:
//
//	LAPLACED_TEST_PG_DSN="host=<host> port=5432 dbname=<db> user=<user> \
//	  sslmode=require password=<password>" \
//	  go test -tags=integration ./internal/storage/...
//
// These run against a disposable database and DROP/recreate the schema.

func openTestPG(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("LAPLACED_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("LAPLACED_TEST_PG_DSN not set; skipping postgres integration test")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open pgx: %v", err)
	}
	if err := db.Ping(); err != nil {
		t.Fatalf("ping pgx: %v", err)
	}
	store := &Store{
		db:      db,
		dialect: postgresDialect{},
		logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	// Clean slate: drop every table this schema creates, then re-init.
	for _, tbl := range []string{
		"history_artifact_refs",
		"outbound_delivery_messages", "outbound_delivery_ops", "outbound_deliveries",
		"history_transport_messages", "response_flags",
		"users", "history", "stats", "rag_logs", "topics", "memory_bank",
		"structured_facts", "fact_history", "reranker_logs", "agent_logs",
		"people", "artifacts", "scopes", "identities", "principals", "channels",
		"project_events", "project_entries", "projects",
	} {
		if _, err := db.Exec("DROP TABLE IF EXISTS " + tbl + " CASCADE"); err != nil {
			t.Fatalf("drop %s: %v", tbl, err)
		}
	}
	if err := store.Init(); err != nil {
		t.Fatalf("init postgres schema: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return store
}

// TestPostgresRoundTrip exercises the dialect-divergent paths end-to-end on a
// real Postgres: uuid scope columns, RETURNING id, BindTime, ON CONFLICT,
// date/bool/avg-age expressions, and pg_database_size.
func TestPostgresRoundTrip(t *testing.T) {
	store := openTestPG(t)
	ctx := context.Background()

	scope := PassthroughScopeID("mattermost", "alice@corp")

	if err := store.UpsertUser(User{ID: scope, Username: "alice", FirstName: "Alice"}); err != nil {
		t.Fatalf("UpsertUser: %v", err)
	}

	if err := store.AddMessageToHistory(scope, Message{UserID: scope, Role: "user", Content: "hello world", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("AddMessageToHistory: %v", err)
	}

	topicID, err := store.CreateTopic(Topic{UserID: scope, Summary: "greeting", StartMsgID: 1, EndMsgID: 1, SizeChars: 11, CreatedAt: time.Now()})
	if err != nil {
		t.Fatalf("CreateTopic: %v", err)
	}
	if topicID == 0 {
		t.Fatal("CreateTopic returned id 0 (RETURNING id failed)")
	}

	factID, err := store.AddFact(Fact{UserID: scope, Relation: "likes", Category: "interest", Content: "photography", Type: "context", Importance: 50, CreatedAt: time.Now(), LastUpdated: time.Now()})
	if err != nil {
		t.Fatalf("AddFact: %v", err)
	}
	if factID == 0 {
		t.Fatal("AddFact returned id 0")
	}

	if err := store.AddStat(Stat{UserID: scope, TokensUsed: 100, CostUSD: 0.01}); err != nil {
		t.Fatalf("AddStat: %v", err)
	}

	// Readbacks — must be non-empty and isolated to the uuid scope.
	facts, err := store.GetFacts(scope)
	if err != nil || len(facts) != 1 {
		t.Fatalf("GetFacts = %d facts, err=%v", len(facts), err)
	}
	if facts[0].UserID != scope {
		t.Fatalf("GetFacts scope round-trip mismatch: got %q want %q", facts[0].UserID, scope)
	}

	topics, err := store.GetTopics(scope)
	if err != nil || len(topics) != 1 {
		t.Fatalf("GetTopics = %d topics, err=%v", len(topics), err)
	}

	stats, err := store.GetStats()
	if err != nil || stats[scope].TokensUsed != 100 {
		t.Fatalf("GetStats = %+v, err=%v", stats[scope], err)
	}

	// Dashboard exercises date(), bool literals, AvgAge.
	dash, err := store.GetDashboardStats(scope)
	if err != nil {
		t.Fatalf("GetDashboardStats: %v", err)
	}
	if dash.TotalTopics != 1 || dash.TotalFacts != 1 || dash.TotalMessages != 1 {
		t.Fatalf("GetDashboardStats unexpected: %+v", dash)
	}

	// pg_database_size path.
	if sz, err := store.GetDBSize(); err != nil || sz <= 0 {
		t.Fatalf("GetDBSize = %d, err=%v", sz, err)
	}

	_ = ctx
}

func TestPostgresRichDeliveryRoundTrip(t *testing.T) {
	store := openTestPG(t)
	scope := PassthroughScopeID("telegram", "rich-delivery-user")
	creatorHistoryID, err := store.AddMessageToHistoryReturningID(scope,
		Message{Role: "user", Content: "stored artifact creator"})
	if err != nil {
		t.Fatalf("AddMessageToHistoryReturningID: %v", err)
	}
	storedArtifactID, err := store.AddArtifact(Artifact{
		UserID: scope, MessageID: creatorHistoryID, FileType: "pdf", FilePath: "stored/report.pdf",
		FileSize: 100, MimeType: "application/pdf", OriginalName: "report.pdf", ContentHash: "pg-stored", State: "ready",
	})
	if err != nil {
		t.Fatalf("AddArtifact(stored): %v", err)
	}
	generatedArtifactID, err := store.AddArtifact(Artifact{
		UserID: scope, MessageID: 0, FileType: "image", FilePath: "generated/image.png",
		FileSize: 200, MimeType: "image/png", OriginalName: "image.png", ContentHash: "pg-generated", State: "ready",
	})
	if err != nil {
		t.Fatalf("AddArtifact(generated): %v", err)
	}

	deliveryID, err := store.CreateOutboundDelivery(OutboundDelivery{
		UserID: scope, Transport: "telegram", ConversationID: "chat-42",
	}, []OutboundDeliveryOperation{
		{Ordinal: 0, Kind: DeliveryOperationRichMedia},
		{Ordinal: 1, Kind: DeliveryOperationMedia},
	})
	if err != nil {
		t.Fatalf("CreateOutboundDelivery: %v", err)
	}
	if err := store.MarkOutboundDeliveryOperationSending(deliveryID, 0); err != nil {
		t.Fatalf("MarkOutboundDeliveryOperationSending(0): %v", err)
	}
	if err := store.CompleteOutboundDeliveryOperation(deliveryID, 0,
		DeliveryOperationStatusConfirmed, DeliveryErrorNone, []string{"900", "901"}); err != nil {
		t.Fatalf("CompleteOutboundDeliveryOperation(0): %v", err)
	}
	if err := store.MarkOutboundDeliveryOperationSending(deliveryID, 1); err != nil {
		t.Fatalf("MarkOutboundDeliveryOperationSending(1): %v", err)
	}
	if err := store.CompleteOutboundDeliveryOperation(deliveryID, 1,
		DeliveryOperationStatusConfirmed, DeliveryErrorNone, []string{"902"}); err != nil {
		t.Fatalf("CompleteOutboundDeliveryOperation(1): %v", err)
	}

	historyID, err := store.PersistOutboundDeliveryReplyWithArtifacts(scope, deliveryID,
		Message{Role: "assistant", Content: "postgres rich reply"}, PersistOutboundArtifacts{
			OwnedArtifactIDs: []int64{generatedArtifactID},
			References: []OutboundArtifactReference{
				{ArtifactID: generatedArtifactID, Ordinal: 0, Mode: artifactdelivery.ModePreview, Source: ArtifactReferenceSourceGenerated},
				{ArtifactID: storedArtifactID, Ordinal: 1, Mode: artifactdelivery.ModeOriginal, Source: ArtifactReferenceSourceStored},
			},
		})
	if err != nil {
		t.Fatalf("PersistOutboundDeliveryReply: %v", err)
	}
	for _, nativeID := range []string{"900", "901", "902"} {
		reply, err := store.GetReplyByTransportMessage(scope, "telegram", "chat-42", nativeID)
		if err != nil {
			t.Fatalf("GetReplyByTransportMessage(%s): %v", nativeID, err)
		}
		if reply == nil || reply.ID != historyID {
			t.Fatalf("GetReplyByTransportMessage(%s) = %+v, want history %d", nativeID, reply, historyID)
		}
	}
	delivery, operations, err := store.GetOutboundDelivery(deliveryID)
	if err != nil {
		t.Fatalf("GetOutboundDelivery: %v", err)
	}
	if delivery.Status != DeliveryStatusConfirmed || delivery.ConfirmedCount != 2 || len(operations) != 2 {
		t.Fatalf("delivery round trip mismatch: delivery=%+v operations=%+v", delivery, operations)
	}
	generatedArtifact, err := store.GetArtifact(scope, generatedArtifactID)
	if err != nil || generatedArtifact.MessageID != historyID {
		t.Fatalf("generated artifact owner = %+v, err=%v; want history %d", generatedArtifact, err, historyID)
	}
	storedArtifact, err := store.GetArtifact(scope, storedArtifactID)
	if err != nil || storedArtifact.MessageID != creatorHistoryID {
		t.Fatalf("stored artifact provenance = %+v, err=%v; want history %d", storedArtifact, err, creatorHistoryID)
	}
	references, err := store.GetHistoryArtifactReferences(scope, historyID)
	if err != nil || len(references) != 2 || references[0].ArtifactID != generatedArtifactID || references[1].ArtifactID != storedArtifactID {
		t.Fatalf("artifact references = %+v, err=%v", references, err)
	}
}

// TestPostgresScopeResolution verifies IsChannelScope and the uuid scope round-trip
// on the postgres backend: a channel scope reports true, a passthrough DM id (no
// scopes row) reports false.
func TestPostgresScopeResolution(t *testing.T) {
	store := openTestPG(t)

	ch, err := store.GetOrCreateChannel("mattermost", "general", "#general")
	if err != nil {
		t.Fatalf("GetOrCreateChannel: %v", err)
	}
	dm := PassthroughScopeID("mattermost", "bob@corp")

	isCh, err := store.IsChannelScope(ch)
	if err != nil || !isCh {
		t.Fatalf("IsChannelScope(channel) = %v, err=%v", isCh, err)
	}
	isDM, err := store.IsChannelScope(dm)
	if err != nil || isDM {
		t.Fatalf("IsChannelScope(dm) = %v, err=%v", isDM, err)
	}
	// Deterministic channel scope.
	again, err := store.GetOrCreateChannel("mattermost", "general", "#general")
	if err != nil || again != ch {
		t.Fatalf("GetOrCreateChannel not deterministic: %q != %q (err=%v)", again, ch, err)
	}
}

// TestPostgresPrincipalModel exercises the normalized identity tables on real
// Postgres: uuid scope binding, the partial unique indexes on principals, the
// `excluded`/COALESCE upserts on channels, and the identity map. These SQL
// constructs are PG-specific risk that SQLite unit tests do not cover.
func TestPostgresPrincipalModel(t *testing.T) {
	store := openTestPG(t)

	// Principal dedup by ad_login across two handles (unified memory).
	sid, created, err := store.GetOrCreatePrincipal(PrincipalInput{
		ObjectGUID: "pg-guid-1", ADLogin: "j.doe", Email: "j.doe@corp", DisplayName: "John Doe",
	})
	if err != nil || !created {
		t.Fatalf("GetOrCreatePrincipal create: sid=%q created=%v err=%v", sid, created, err)
	}
	again, created, err := store.GetOrCreatePrincipal(PrincipalInput{ObjectGUID: "pg-guid-1"})
	if err != nil || created || again != sid {
		t.Fatalf("GetOrCreatePrincipal dedup: again=%q created=%v err=%v (want %q)", again, created, err, sid)
	}
	p, err := store.GetPrincipal(sid)
	if err != nil || p == nil || p.ADLogin != "j.doe" {
		t.Fatalf("GetPrincipal: %+v err=%v", p, err)
	}

	// Two principals with NULL keys must coexist (partial unique index ignores NULL).
	a, _, err := store.GetOrCreatePrincipal(PrincipalInput{DisplayName: "Anon A"})
	if err != nil {
		t.Fatalf("anon a: %v", err)
	}
	b, _, err := store.GetOrCreatePrincipal(PrincipalInput{DisplayName: "Anon B"})
	if err != nil {
		t.Fatalf("anon b: %v", err)
	}
	if a == b {
		t.Fatalf("NULL-key principals collided: %q", a)
	}

	// Channel: deterministic scope, IsChannelScope true, display-name upsert.
	csid, err := store.GetOrCreateChannel("mattermost", "general", "#general")
	if err != nil || csid != PassthroughScopeID("mattermost", "general") {
		t.Fatalf("GetOrCreateChannel: csid=%q err=%v", csid, err)
	}
	if isCh, err := store.IsChannelScope(csid); err != nil || !isCh {
		t.Fatalf("IsChannelScope(channel) = %v err=%v", isCh, err)
	}
	if _, err := store.GetOrCreateChannel("mattermost", "general", ""); err != nil {
		t.Fatalf("channel re-upsert: %v", err)
	}
	ch, err := store.GetChannel(csid)
	if err != nil || ch == nil || ch.DisplayName != "#general" {
		t.Fatalf("GetChannel: %+v err=%v (empty name must not clobber)", ch, err)
	}

	// Identity map: two handles → one principal scope, re-read.
	if err := store.PutIdentity("mattermost", "uX", sid); err != nil {
		t.Fatalf("PutIdentity: %v", err)
	}
	idn, err := store.GetIdentity("mattermost", "uX")
	if err != nil || idn == nil || idn.ScopeID != sid {
		t.Fatalf("GetIdentity: %+v err=%v", idn, err)
	}
}

// TestPostgresUserIsolation mirrors the SQLite Test*UserIsolation suites on the
// Postgres backend: the partition-key filter (WHERE user_id = ?) must hold for
// uuid scopes too — no cross-scope read, by-id fetch, or delete may leak.
func TestPostgresUserIsolation(t *testing.T) {
	store := openTestPG(t)
	ctx := context.Background()

	s1 := PassthroughScopeID("mattermost", "user-one")
	s2 := PassthroughScopeID("mattermost", "user-two")

	f1, err := store.AddFact(Fact{UserID: s1, Relation: "is", Category: "private", Content: "s1 secret", Type: "identity", Importance: 100})
	if err != nil {
		t.Fatalf("AddFact s1: %v", err)
	}
	f2, err := store.AddFact(Fact{UserID: s2, Relation: "is", Category: "private", Content: "s2 secret", Type: "identity", Importance: 100})
	if err != nil {
		t.Fatalf("AddFact s2: %v", err)
	}
	tp1, err := store.CreateTopic(Topic{UserID: s1, Summary: "s1 topic", StartMsgID: 1, EndMsgID: 1})
	if err != nil {
		t.Fatalf("CreateTopic s1: %v", err)
	}
	if err := store.AddMessageToHistory(s1, Message{UserID: s1, Role: "user", Content: "s1 msg"}); err != nil {
		t.Fatalf("AddMessage s1: %v", err)
	}
	a1, err := store.AddArtifact(Artifact{UserID: s1, MessageID: 1, FileType: "image", FilePath: "/s1.jpg", ContentHash: "h-s1", State: "ready"})
	if err != nil {
		t.Fatalf("AddArtifact s1: %v", err)
	}

	// GetFacts is scoped.
	if facts, err := store.GetFacts(s1); err != nil || len(facts) != 1 || facts[0].Content != "s1 secret" {
		t.Fatalf("GetFacts(s1) leaked or missing: %+v err=%v", facts, err)
	}

	// By-id fetches cannot cross scopes.
	if facts, _ := store.GetFactsByIDs(s1, []int64{f2}); len(facts) != 0 {
		t.Errorf("GetFactsByIDs(s1, f2) leaked %d fact(s)", len(facts))
	}
	if tops, _ := store.GetTopicsByIDs(s2, []int64{tp1}); len(tops) != 0 {
		t.Errorf("GetTopicsByIDs(s2, tp1) leaked %d topic(s)", len(tops))
	}
	if arts, _ := store.GetArtifactsByIDs(s2, []int64{a1}); len(arts) != 0 {
		t.Errorf("GetArtifactsByIDs(s2, a1) leaked %d artifact(s)", len(arts))
	}

	// Delete cannot cross scopes: s2 deleting s1's fact must not remove it.
	_ = store.DeleteFact(s2, f1)
	if facts, _ := store.GetFacts(s1); len(facts) != 1 {
		t.Errorf("cross-scope DeleteFact removed s1's fact (have %d)", len(facts))
	}

	_ = ctx
}

// TestPostgresUnifiedMemory is the unified-memory payoff on Postgres: two transport
// handles of the same person resolve (via the principal) to one scope, so memory
// written under that scope is recalled regardless of which handle is used.
func TestPostgresUnifiedMemory(t *testing.T) {
	store := openTestPG(t)

	scope, created, err := store.GetOrCreatePrincipal(PrincipalInput{ADLogin: "j.doe", DisplayName: "John Doe"})
	if err != nil || !created {
		t.Fatalf("GetOrCreatePrincipal: scope=%q created=%v err=%v", scope, created, err)
	}

	// Two handles (different transports) of the same person link to the scope.
	if err := store.PutIdentity("mattermost", "mm-26-char-id", scope); err != nil {
		t.Fatalf("PutIdentity time: %v", err)
	}
	if err := store.PutIdentity("telegram", "777", scope); err != nil {
		t.Fatalf("PutIdentity telegram: %v", err)
	}

	// Memory written once under the scope.
	if _, err := store.AddFact(Fact{UserID: scope, Relation: "likes", Category: "interest", Content: "astrophotography", Type: "context", Importance: 60}); err != nil {
		t.Fatalf("AddFact: %v", err)
	}

	// Recall via EITHER handle resolves to the same scope and sees the fact.
	for _, h := range []struct{ transport, native string }{{"mattermost", "mm-26-char-id"}, {"telegram", "777"}} {
		idn, err := store.GetIdentity(h.transport, h.native)
		if err != nil || idn == nil {
			t.Fatalf("GetIdentity %s/%s: %+v err=%v", h.transport, h.native, idn, err)
		}
		if idn.ScopeID != scope {
			t.Fatalf("handle %s/%s resolved to %q, want shared scope %q", h.transport, h.native, idn.ScopeID, scope)
		}
		facts, err := store.GetFacts(idn.ScopeID)
		if err != nil || len(facts) != 1 || facts[0].Content != "astrophotography" {
			t.Fatalf("recall via %s/%s missing shared memory: %+v err=%v", h.transport, h.native, facts, err)
		}
	}
}

// TestPostgresEmbeddingShape guards the v0.7.0-class failure mode (empty RAG from
// a silent vector shape mismatch) on Postgres: an embedding stored as JSON-in-
// bytea must round-trip with its exact dimension and values, both via the scoped
// read and via the cross-user index loader the in-memory vector index uses.
func TestPostgresEmbeddingShape(t *testing.T) {
	store := openTestPG(t)
	scope := PassthroughScopeID("mattermost", "vec-user")

	emb := make([]float32, 1536)
	for i := range emb {
		emb[i] = float32(i%7)*0.013 - 0.04 // distinctive, non-trivial values
	}

	factID, err := store.AddFact(Fact{UserID: scope, Relation: "is", Category: "x", Content: "embedded fact", Type: "context", Importance: 10, Embedding: emb})
	if err != nil {
		t.Fatalf("AddFact with embedding: %v", err)
	}
	if _, err := store.CreateTopic(Topic{UserID: scope, Summary: "embedded topic", StartMsgID: 1, EndMsgID: 1, Embedding: emb}); err != nil {
		t.Fatalf("CreateTopic with embedding: %v", err)
	}

	assertEmb := func(label string, got []float32) {
		if len(got) != len(emb) {
			t.Fatalf("%s: embedding dim %d, want %d (shape mismatch — RAG would return empty)", label, len(got), len(emb))
		}
		for i := range emb {
			if got[i] != emb[i] {
				t.Fatalf("%s: embedding[%d] = %v, want %v (bytea round-trip corrupted)", label, i, got[i], emb[i])
			}
		}
	}

	// Scoped read path.
	facts, err := store.GetFacts(scope)
	if err != nil || len(facts) != 1 {
		t.Fatalf("GetFacts: %+v err=%v", facts, err)
	}
	assertEmb("GetFacts", facts[0].Embedding)

	// Cross-user index-loader path (what the in-memory vector index reads at startup).
	all, err := store.GetAllFacts()
	if err != nil {
		t.Fatalf("GetAllFacts: %v", err)
	}
	var found bool
	for _, f := range all {
		if f.ID == factID {
			assertEmb("GetAllFacts", f.Embedding)
			found = true
		}
	}
	if !found {
		t.Fatal("GetAllFacts did not return the embedded fact")
	}

	topics, err := store.GetTopics(scope)
	if err != nil || len(topics) != 1 {
		t.Fatalf("GetTopics: %+v err=%v", topics, err)
	}
	assertEmb("GetTopics", topics[0].Embedding)
}

// TestPostgresMaintenanceCleanup covers the retention queries, which use a
// derived table that Postgres requires to be aliased (SQLite does not, so the
// unit tests cannot catch a missing alias).
func TestPostgresMaintenanceCleanup(t *testing.T) {
	store := openTestPG(t)

	alice := PassthroughScopeID("mattermost", "alice@corp")
	bob := PassthroughScopeID("mattermost", "bob@corp")

	for i := 0; i < 5; i++ {
		if err := store.AddFactHistory(FactHistory{FactID: int64(i + 1), UserID: alice, Action: "add", NewContent: "fact"}); err != nil {
			t.Fatalf("AddFactHistory(alice): %v", err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := store.AddFactHistory(FactHistory{FactID: int64(i + 10), UserID: bob, Action: "add", NewContent: "fact"}); err != nil {
			t.Fatalf("AddFactHistory(bob): %v", err)
		}
	}
	deleted, err := store.CleanupFactHistory(2)
	if err != nil {
		t.Fatalf("CleanupFactHistory: %v", err)
	}
	if deleted != 4 {
		t.Fatalf("CleanupFactHistory deleted = %d, want 4", deleted)
	}
	if n, err := store.CountFactHistory(); err != nil || n != 4 {
		t.Fatalf("CountFactHistory = %d, err=%v, want 4", n, err)
	}

	for i := 0; i < 5; i++ {
		if err := store.AddAgentLog(AgentLog{UserID: alice, AgentType: "chat", Success: true}); err != nil {
			t.Fatalf("AddAgentLog(alice/chat): %v", err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := store.AddAgentLog(AgentLog{UserID: alice, AgentType: "reranker", Success: true}); err != nil {
			t.Fatalf("AddAgentLog(alice/reranker): %v", err)
		}
	}
	deleted, err = store.CleanupAgentLogs(2, 0)
	if err != nil {
		t.Fatalf("CleanupAgentLogs: %v", err)
	}
	if deleted != 4 {
		t.Fatalf("CleanupAgentLogs deleted = %d, want 4 (3 chat + 1 reranker)", deleted)
	}
	if n, err := store.CountAgentLogs(); err != nil || n != 4 {
		t.Fatalf("CountAgentLogs = %d, err=%v, want 4", n, err)
	}
}

// TestPostgresArtifactOriginalNamePrefix checks the substr()-based prefix
// filter behaves on Postgres as on SQLite: case-sensitive, no wildcards,
// scoped to one user.
func TestPostgresArtifactOriginalNamePrefix(t *testing.T) {
	store := openTestPG(t)
	u1, u2 := PassthroughScopeID("mattermost", "user-one"), PassthroughScopeID("mattermost", "user-two")
	add := func(userID ScopeID, name, hash string) int64 {
		t.Helper()
		id, err := store.AddArtifact(Artifact{
			UserID: userID, FileType: "document", FilePath: "/n/" + hash, FileSize: 1,
			MimeType: "text/markdown", OriginalName: name, ContentHash: hash, State: "pending",
		})
		if err != nil {
			t.Fatalf("add artifact: %v", err)
		}
		return id
	}
	full := add(u1, "youtube_AbCdEfGhIjK.md", "p1")
	rewatch := add(u1, "youtube_AbCdEfGhIjK_20261214T120000Z.md", "p2")
	add(u1, "youtube_abcdefghijk.md", "p3")
	add(u1, "youtubeXAbCdEfGhIjK.md", "p4")
	add(u2, "youtube_AbCdEfGhIjK.md", "p5")

	got, total, err := store.GetArtifacts(ArtifactFilter{UserID: u1, OriginalNamePrefix: "youtube_AbCdEfGhIjK"}, 50, 0)
	if err != nil {
		t.Fatalf("GetArtifacts: %v", err)
	}
	if total != 2 || len(got) != 2 || got[0].ID != rewatch || got[1].ID != full {
		t.Fatalf("want [%d %d] total 2, got %d rows total %d: %+v", rewatch, full, len(got), total, got)
	}
}

// TestPostgresProjectCards round-trips project cards on Postgres: RETURNING
// ids, the prev_value upsert, the optimistic lock, scoping and reset.
func TestPostgresProjectCards(t *testing.T) {
	store := openTestPG(t)
	ctx := context.Background()
	s1 := PassthroughScopeID("mattermost", "project-one")
	s2 := PassthroughScopeID("mattermost", "project-two")

	id, err := store.CreateProject(ctx, Project{UserID: s1, Title: "Garden shed", Summary: "foundation"},
		[]ProjectEntry{{Section: "plan", Label: "size", Value: "3x4 m", Source: SourceUser}},
		[]ProjectEvent{{Op: ProjectOpCreate}})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	v, err := store.ApplyProjectChange(ctx, ProjectChange{ProjectID: id, UserID: s1, ExpectedVersion: 1,
		Upserts: []ProjectEntry{{Section: "plan", Label: "size", Value: "3x5 m", Source: SourceUser}},
		Events:  []ProjectEvent{{Op: ProjectOpSet, Section: "plan", Label: "size", Reason: "bigger"}}})
	if err != nil || v != 2 {
		t.Fatalf("ApplyProjectChange: v=%d err=%v", v, err)
	}
	if _, err := store.ApplyProjectChange(ctx, ProjectChange{ProjectID: id, UserID: s1, ExpectedVersion: 1}); err != ErrProjectVersionConflict {
		t.Fatalf("stale version: want conflict, got %v", err)
	}
	entries, err := store.GetProjectEntries(ctx, s1, id)
	if err != nil || len(entries) != 1 || entries[0].Value != "3x5 m" || entries[0].PrevValue == nil || *entries[0].PrevValue != "3x4 m" {
		t.Fatalf("entries after update: %+v err=%v", entries, err)
	}
	status := ProjectCompleted
	if _, err := store.ApplyProjectChange(ctx, ProjectChange{ProjectID: id, UserID: s1, ExpectedVersion: 2, Status: &status}); err != nil {
		t.Fatalf("complete: %v", err)
	}
	p, err := store.GetProject(ctx, s1, id)
	if err != nil || p.ClosedAt == nil || p.Version != 3 {
		t.Fatalf("closed project: %+v err=%v", p, err)
	}
	if err := store.TouchProjects(ctx, s1, []int64{id}, time.Now()); err != nil {
		t.Fatalf("TouchProjects: %v", err)
	}

	// Scoping: s2 sees nothing and cannot write.
	if _, err := store.GetProject(ctx, s2, id); err != ErrProjectNotFound {
		t.Fatalf("GetProject(s2) leaked: %v", err)
	}
	if list, _ := store.ListProjects(ctx, s2); len(list) != 0 {
		t.Fatalf("ListProjects(s2) leaked: %+v", list)
	}
	if _, err := store.ApplyProjectChange(ctx, ProjectChange{ProjectID: id, UserID: s2, ExpectedVersion: 3}); err != ErrProjectNotFound {
		t.Fatalf("ApplyProjectChange(s2): want not found, got %v", err)
	}
	if events, err := store.GetProjectEvents(ctx, s1, id, 10); err != nil || len(events) != 2 {
		t.Fatalf("events: %+v err=%v", events, err)
	}

	if err := store.ResetUserData(s1); err != nil {
		t.Fatalf("ResetUserData: %v", err)
	}
	if list, _ := store.ListProjects(ctx, s1); len(list) != 0 {
		t.Fatalf("projects survived reset: %+v", list)
	}
}
