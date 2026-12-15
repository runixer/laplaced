package migrations

import (
	"database/sql"
	"io"
	"log/slog"
	"testing"

	_ "modernc.org/sqlite"
)

func testLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestRunner(t *testing.T) {
	t.Run("fresh database runs all migrations", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		runner := NewRunner(db, testLogger())
		if err := runner.Run(); err != nil {
			t.Fatalf("Run() failed: %v", err)
		}

		// Check schema_version table
		var version int
		err = db.QueryRow("SELECT MAX(version) FROM schema_version").Scan(&version)
		if err != nil {
			t.Fatalf("Failed to query version: %v", err)
		}

		// Should be at least version 8 (latest migration)
		if version < 9 {
			t.Errorf("Expected version >= 9, got %d", version)
		}

		// Verify key tables exist
		tables := []string{
			"users", "history", "stats", "topics", "structured_facts",
			"fact_history", "reranker_logs", "agent_logs", "people", "artifacts",
			"history_transport_messages", "outbound_deliveries",
			"outbound_delivery_ops", "outbound_delivery_messages",
			"schema_version",
		}
		for _, table := range tables {
			var count int
			err = db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&count)
			if err != nil {
				t.Errorf("Failed to check table %s: %v", table, err)
			}
			if count == 0 {
				t.Errorf("Table %s does not exist", table)
			}
		}
	})

	t.Run("re-run is idempotent", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		runner := NewRunner(db, testLogger())

		// First run
		if err := runner.Run(); err != nil {
			t.Fatalf("First Run() failed: %v", err)
		}

		// Second run should not fail
		if err := runner.Run(); err != nil {
			t.Fatalf("Second Run() failed: %v", err)
		}

		// Version should be the same
		var version int
		err = db.QueryRow("SELECT MAX(version) FROM schema_version").Scan(&version)
		if err != nil {
			t.Fatalf("Failed to query version: %v", err)
		}
		if version < 9 {
			t.Errorf("Expected version >= 9, got %d", version)
		}
	})

	t.Run("bootstrap existing database", func(t *testing.T) {
		db, err := sql.Open("sqlite", ":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()

		// Simulate existing database by creating artifacts table manually
		_, err = db.Exec(`
			CREATE TABLE IF NOT EXISTS artifacts (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				user_id INTEGER NOT NULL,
				message_id INTEGER NOT NULL,
				file_type TEXT NOT NULL,
				file_path TEXT NOT NULL,
				content_hash TEXT NOT NULL,
				state TEXT NOT NULL DEFAULT 'pending',
				UNIQUE(user_id, content_hash)
			)
		`)
		if err != nil {
			t.Fatal(err)
		}

		// Create schema_version table first (as runner does)
		_, err = db.Exec(`
			CREATE TABLE IF NOT EXISTS schema_version (
				version INTEGER PRIMARY KEY,
				applied_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
				description TEXT
			)
		`)
		if err != nil {
			t.Fatal(err)
		}

		runner := NewRunner(db, testLogger())
		if err := runner.Run(); err != nil {
			t.Fatalf("Run() failed: %v", err)
		}

		// Check that all versions are marked as applied (bootstrap effect)
		var count int
		err = db.QueryRow("SELECT COUNT(*) FROM schema_version").Scan(&count)
		if err != nil {
			t.Fatalf("Failed to count migrations: %v", err)
		}

		// Bootstrap should have inserted all versions 1-9
		if count < 9 {
			t.Errorf("Expected >= 9 migrations applied, got %d", count)
		}
	})
}

func TestMigration020_RichDeliveryArtifactRefs(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	runner := NewRunner(db, testLogger())
	if err := runner.Run(); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}
	var version int
	if err := db.QueryRow("SELECT MAX(version) FROM schema_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if version < 20 {
		t.Fatalf("schema version = %d, want >= 20", version)
	}
	for _, table := range []string{
		"history_transport_messages", "outbound_deliveries",
		"outbound_delivery_ops", "outbound_delivery_messages", "history_artifact_refs",
	} {
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&count); err != nil {
			t.Fatalf("lookup %s: %v", table, err)
		}
		if count != 1 {
			t.Errorf("table %s count = %d, want 1", table, count)
		}
	}

	// All payload-like columns are deliberately absent from the content-free
	// ledger. This guards against a future convenience change leaking content.
	for _, table := range []string{"outbound_deliveries", "outbound_delivery_ops", "outbound_delivery_messages"} {
		for _, forbidden := range []string{"content", "prompt", "url", "path", "error_message"} {
			var count int
			if err := db.QueryRow("SELECT COUNT(*) FROM pragma_table_info(?) WHERE name=?", table, forbidden).Scan(&count); err != nil {
				t.Fatalf("pragma_table_info(%s): %v", table, err)
			}
			if count != 0 {
				t.Errorf("content-free table %s unexpectedly has column %s", table, forbidden)
			}
		}
	}

	// The table-only migration is safe to replay manually.
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateRichDelivery(tx); err != nil {
		t.Fatalf("second run of migrateRichDelivery: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func TestMigration009_EmbeddingVersion(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	runner := NewRunner(db, testLogger())
	if err := runner.Run(); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}

	// Every embedded-table must have embedding_version column after migration 9.
	for _, table := range []string{"topics", "structured_facts", "people", "artifacts"} {
		var count int
		err = db.QueryRow(
			"SELECT COUNT(*) FROM pragma_table_info(?) WHERE name='embedding_version'",
			table,
		).Scan(&count)
		if err != nil {
			t.Fatalf("pragma_table_info(%s): %v", table, err)
		}
		if count != 1 {
			t.Errorf("%s: expected embedding_version column, got %d", table, count)
		}
	}

	// Idempotency: re-running the migration logic on top of its own result
	// must not fail (the runner won't call it again, but the column-exists
	// guard protects against manual replays).
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateEmbeddingVersion(tx); err != nil {
		t.Fatalf("second run of migrateEmbeddingVersion: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// TestMigration016_ResponseFlags verifies the trace_id column on history and the
// response_flags table exist after the full migration chain, and that the
// column-guard makes a manual replay idempotent.
func TestMigration016_ResponseFlags(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	runner := NewRunner(db, testLogger())
	if err := runner.Run(); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}

	var col int
	if err := db.QueryRow(
		"SELECT COUNT(*) FROM pragma_table_info('history') WHERE name='trace_id'",
	).Scan(&col); err != nil {
		t.Fatalf("pragma_table_info(history): %v", err)
	}
	if col != 1 {
		t.Errorf("history: expected trace_id column, got %d", col)
	}

	var tbl int
	if err := db.QueryRow(
		"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='response_flags'",
	).Scan(&tbl); err != nil {
		t.Fatalf("sqlite_master: %v", err)
	}
	if tbl != 1 {
		t.Errorf("expected response_flags table, got %d", tbl)
	}

	// Idempotency: a manual replay must not fail (column/table guards).
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateResponseFlags(tx); err != nil {
		t.Fatalf("second run of migrateResponseFlags: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// TestMigration010_Scopes verifies the transitional scopes table in isolation.
// Migration 014 supersedes it (drops + normalizes), so we exercise migrateScopes
// directly rather than via the full chain.
func TestMigration010_Scopes(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateScopes(tx); err != nil {
		t.Fatalf("migrateScopes: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	for _, col := range []string{"transport", "scope_type", "native_id", "internal_id"} {
		var count int
		if err := db.QueryRow(
			"SELECT COUNT(*) FROM pragma_table_info('scopes') WHERE name=?", col,
		).Scan(&count); err != nil {
			t.Fatalf("pragma_table_info(scopes): %v", err)
		}
		if count != 1 {
			t.Errorf("scopes: expected column %s, got %d", col, count)
		}
	}

	// UNIQUE(transport, native_id) must reject duplicates.
	if _, err := db.Exec("INSERT INTO scopes (transport, scope_type, native_id, internal_id) VALUES ('time','user','abc',1)"); err != nil {
		t.Fatalf("first insert: %v", err)
	}
	if _, err := db.Exec("INSERT INTO scopes (transport, scope_type, native_id, internal_id) VALUES ('time','user','abc',2)"); err == nil {
		t.Error("expected UNIQUE(transport, native_id) violation, got nil")
	}
}

// TestMigration014_PrincipalModel verifies that the full chain ends with the
// normalized principal identity schema: a thin scopes registry plus identities,
// principals, and channels tables.
func TestMigration014_PrincipalModel(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	runner := NewRunner(db, testLogger())
	if err := runner.Run(); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}

	// All four tables exist.
	for _, table := range []string{"scopes", "identities", "principals", "channels"} {
		var count int
		if err := db.QueryRow(
			"SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", table,
		).Scan(&count); err != nil {
			t.Fatalf("sqlite_master(%s): %v", table, err)
		}
		if count != 1 {
			t.Errorf("expected table %s to exist", table)
		}
	}

	// scopes is the normalized registry: id + scope_type, not the transitional
	// transport/native_id/internal_id shape.
	for _, col := range []string{"id", "scope_type", "display_name"} {
		var count int
		if err := db.QueryRow(
			"SELECT COUNT(*) FROM pragma_table_info('scopes') WHERE name=?", col,
		).Scan(&count); err != nil {
			t.Fatalf("pragma_table_info(scopes): %v", err)
		}
		if count != 1 {
			t.Errorf("scopes: expected normalized column %s, got %d", col, count)
		}
	}
	var legacy int
	if err := db.QueryRow(
		"SELECT COUNT(*) FROM pragma_table_info('scopes') WHERE name='internal_id'",
	).Scan(&legacy); err != nil {
		t.Fatalf("pragma_table_info(scopes): %v", err)
	}
	if legacy != 0 {
		t.Error("scopes still has transitional internal_id column after migration 014")
	}

	// Partial unique index on principals.ad_login rejects duplicate non-null logins.
	if _, err := db.Exec("INSERT INTO scopes (id, scope_type) VALUES ('s1','principal'),('s2','principal')"); err != nil {
		t.Fatalf("seed scopes: %v", err)
	}
	if _, err := db.Exec("INSERT INTO principals (scope_id, ad_login) VALUES ('s1','j.doe')"); err != nil {
		t.Fatalf("first principal: %v", err)
	}
	if _, err := db.Exec("INSERT INTO principals (scope_id, ad_login) VALUES ('s2','j.doe')"); err == nil {
		t.Error("expected UNIQUE ad_login violation, got nil")
	}
	// But two NULL ad_logins must coexist (partial index ignores NULLs).
	if _, err := db.Exec("INSERT INTO scopes (id, scope_type) VALUES ('s3','principal'),('s4','principal')"); err != nil {
		t.Fatalf("seed scopes 2: %v", err)
	}
	if _, err := db.Exec("INSERT INTO principals (scope_id) VALUES ('s3'),('s4')"); err != nil {
		t.Errorf("two NULL ad_logins should coexist: %v", err)
	}
}

func TestMigration011_PersonExternalID(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	runner := NewRunner(db, testLogger())
	if err := runner.Run(); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}

	for _, col := range []string{"external_transport", "external_id"} {
		var count int
		if err := db.QueryRow(
			"SELECT COUNT(*) FROM pragma_table_info('people') WHERE name=?", col,
		).Scan(&count); err != nil {
			t.Fatalf("pragma_table_info(people): %v", err)
		}
		if count != 1 {
			t.Errorf("people: expected column %s, got %d", col, count)
		}
	}

	// Backfill: an existing telegram person gets ('telegram', telegram_id).
	if _, err := db.Exec("INSERT INTO people (user_id, display_name, telegram_id) VALUES (1, 'John', 42)"); err != nil {
		t.Fatalf("insert person: %v", err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := migratePersonExternalID(tx); err != nil { // idempotent replay also backfills
		t.Fatalf("replay migratePersonExternalID: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	var tr, eid string
	if err := db.QueryRow("SELECT external_transport, external_id FROM people WHERE telegram_id=42").Scan(&tr, &eid); err != nil {
		t.Fatalf("query backfill: %v", err)
	}
	if tr != "telegram" || eid != "42" {
		t.Errorf("backfill mismatch: got (%q,%q), want (telegram,42)", tr, eid)
	}
}

func TestMigration012_HistoryAttribution(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	runner := NewRunner(db, testLogger())
	if err := runner.Run(); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}

	for _, col := range []string{"author", "message_id", "conversation_id"} {
		var count int
		if err := db.QueryRow(
			"SELECT COUNT(*) FROM pragma_table_info('history') WHERE name=?", col,
		).Scan(&count); err != nil {
			t.Fatalf("pragma_table_info(history): %v", err)
		}
		if count != 1 {
			t.Errorf("history: expected column %s, got %d", col, count)
		}
	}
}

// TestMigration004_Backfill tests the backfill logic in size_tracking migration.
// This is the only migration with non-trivial business logic (calculating size from messages).
func TestMigration004_Backfill(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Setup: create initial schema without size_chars column
	_, err = db.Exec(`
		CREATE TABLE users (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			telegram_id INTEGER NOT NULL UNIQUE,
			username TEXT,
			first_name TEXT,
			last_name TEXT,
			language_code TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		)
	`)
	if err != nil {
		t.Fatal(err)
	}

	_, err = db.Exec(`
		CREATE TABLE history (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			role TEXT NOT NULL,
			content TEXT NOT NULL,
			topic_id INTEGER,
			timestamp TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (user_id) REFERENCES users(id)
		)
	`)
	if err != nil {
		t.Fatal(err)
	}

	_, err = db.Exec(`
		CREATE TABLE topics (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id INTEGER NOT NULL,
			start_msg_id INTEGER NOT NULL,
			end_msg_id INTEGER NOT NULL,
			summary TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			FOREIGN KEY (user_id) REFERENCES users(id),
			FOREIGN KEY (start_msg_id) REFERENCES history(id),
			FOREIGN KEY (end_msg_id) REFERENCES history(id)
		)
	`)
	if err != nil {
		t.Fatal(err)
	}

	// Create a topic and some messages
	var topicID int64
	err = db.QueryRow("INSERT INTO topics (user_id, start_msg_id, end_msg_id) VALUES (1, 1, 1) RETURNING id").Scan(&topicID)
	if err != nil {
		t.Fatal(err)
	}

	_, err = db.Exec("INSERT INTO history (user_id, role, content, topic_id) VALUES (1, 'user', 'hello world', ?)", topicID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec("INSERT INTO history (user_id, role, content, topic_id) VALUES (1, 'assistant', 'hi there', ?)", topicID)
	if err != nil {
		t.Fatal(err)
	}

	// Run migration
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := migrateSizeTracking(tx); err != nil {
		t.Fatalf("migrateSizeTracking failed: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	// Check backfill happened (should have calculated size from messages)
	var sizeChars int
	err = db.QueryRow("SELECT size_chars FROM topics WHERE id = ?", topicID).Scan(&sizeChars)
	if err != nil {
		t.Fatalf("Failed to query size_chars: %v", err)
	}
	// "hello world" (11) + "hi there" (8) = 19
	if sizeChars != 19 {
		t.Errorf("Expected size_chars = 19, got %d", sizeChars)
	}
}

func TestMigration021_ProjectCards(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if err := NewRunner(db, testLogger()).Run(); err != nil {
		t.Fatalf("Run() failed: %v", err)
	}
	for _, table := range []string{"projects", "project_entries", "project_events"} {
		var count int
		if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name=?", table).Scan(&count); err != nil {
			t.Fatalf("lookup %s: %v", table, err)
		}
		if count != 1 {
			t.Fatalf("table %s missing", table)
		}
	}
	// Status and provenance are constrained at the schema level too.
	if _, err := db.Exec(`INSERT INTO projects (user_id, title, status) VALUES ('u', 't', 'bogus')`); err == nil {
		t.Fatal("invalid project status accepted")
	}
	if _, err := db.Exec(`INSERT INTO projects (user_id, title) VALUES ('u', 't')`); err != nil {
		t.Fatalf("insert project: %v", err)
	}
	if _, err := db.Exec(`INSERT INTO project_entries (project_id, user_id, section, label, value, source) VALUES (1, 'u', 's', 'l', 'v', 'guess')`); err == nil {
		t.Fatal("invalid entry source accepted")
	}
}
