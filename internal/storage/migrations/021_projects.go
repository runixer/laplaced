package migrations

import "database/sql"

func init() {
	Register(Migration{
		Version:     21,
		Description: "Projects: structured cards for the user's ongoing efforts",
		Up:          migrateProjects,
	})
}

// migrateProjects adds the project card store.
//
//   - projects        : one row per ongoing effort (a sweater, a renovation, a
//     training plan). version is an optimistic-lock counter bumped by every
//     change, so a writer working from a stale read is rejected instead of
//     silently overwriting a newer card.
//   - project_entries : the card's current values, one row per
//     (section, label). source records where the value came from (the user's
//     own measurement, a third-party source such as a pattern author, a
//     computation, or a decision agreed in conversation). prev_value keeps
//     the value it replaced, so a re-decided number reads "was X".
//   - project_events  : append-only change log. Superseded values are kept
//     here, which makes number drift visible and every change reversible.
func migrateProjects(tx *sql.Tx) error {
	_, err := tx.Exec(`
		CREATE TABLE IF NOT EXISTS projects (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			user_id      TEXT NOT NULL,
			title        TEXT NOT NULL,
			status       TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'paused', 'completed', 'archived')),
			summary      TEXT NOT NULL DEFAULT '',
			next_step    TEXT NOT NULL DEFAULT '',
			version      INTEGER NOT NULL DEFAULT 1,
			created_at   TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at   TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			last_used_at TIMESTAMP,
			closed_at    TIMESTAMP
		);
		CREATE INDEX IF NOT EXISTS idx_projects_user_status ON projects(user_id, status);

		CREATE TABLE IF NOT EXISTS project_entries (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL,
			user_id    TEXT NOT NULL,
			section    TEXT NOT NULL,
			label      TEXT NOT NULL,
			value      TEXT NOT NULL,
			prev_value TEXT,
			source     TEXT NOT NULL CHECK (source IN ('user', 'source', 'computed', 'agreed')),
			source_ref TEXT NOT NULL DEFAULT '',
			note       TEXT NOT NULL DEFAULT '',
			position   INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP,
			UNIQUE(project_id, section, label)
		);
		CREATE INDEX IF NOT EXISTS idx_project_entries_project ON project_entries(user_id, project_id, position);

		CREATE TABLE IF NOT EXISTS project_events (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			project_id INTEGER NOT NULL,
			user_id    TEXT NOT NULL,
			actor      TEXT NOT NULL,
			op         TEXT NOT NULL,
			section    TEXT NOT NULL DEFAULT '',
			label      TEXT NOT NULL DEFAULT '',
			old_value  TEXT,
			new_value  TEXT,
			old_source TEXT,
			new_source TEXT,
			reason     TEXT NOT NULL DEFAULT '',
			trace_id   TEXT,
			created_at TIMESTAMP DEFAULT CURRENT_TIMESTAMP
		);
		CREATE INDEX IF NOT EXISTS idx_project_events_project ON project_events(user_id, project_id, id)
	`)
	return err
}
