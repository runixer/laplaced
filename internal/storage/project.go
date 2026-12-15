package storage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ProjectStatus is the lifecycle state of a project card.
type ProjectStatus string

const (
	// ProjectActive projects are offered to retrieval and listed in context.
	ProjectActive ProjectStatus = "active"
	// ProjectPaused projects are kept but not offered until resumed.
	ProjectPaused ProjectStatus = "paused"
	// ProjectCompleted projects are finished; kept for later reference.
	ProjectCompleted ProjectStatus = "completed"
	// ProjectArchived projects are hidden from every listing but the UI.
	ProjectArchived ProjectStatus = "archived"
)

// ValidProjectStatus reports whether s is a known lifecycle state.
func ValidProjectStatus(s ProjectStatus) bool {
	switch s {
	case ProjectActive, ProjectPaused, ProjectCompleted, ProjectArchived:
		return true
	}
	return false
}

// ProjectSource records where a card value came from. Keeping the user's own
// numbers apart from a third party's (a pattern author, a video, a website)
// is the point of the card: mixing them up is the failure it exists to stop.
type ProjectSource string

const (
	// SourceUser is the user's own measurement, choice or report.
	SourceUser ProjectSource = "user"
	// SourceExternal is taken from a third-party source (pattern, video,
	// article, instructions); ProjectEntry.SourceRef names it.
	SourceExternal ProjectSource = "source"
	// SourceComputed is derived by calculation; the note carries the inputs.
	SourceComputed ProjectSource = "computed"
	// SourceAgreed is a decision or plan settled together in conversation.
	SourceAgreed ProjectSource = "agreed"
)

// ValidProjectSource reports whether s is a known provenance value.
func ValidProjectSource(s ProjectSource) bool {
	switch s {
	case SourceUser, SourceExternal, SourceComputed, SourceAgreed:
		return true
	}
	return false
}

// Project is the header of a project card.
type Project struct {
	ID         int64
	UserID     ScopeID
	Title      string
	Status     ProjectStatus
	Summary    string // one line: what it is and where it stands
	NextStep   string
	Version    int64 // optimistic-lock counter, bumped by every change
	CreatedAt  time.Time
	UpdatedAt  time.Time
	LastUsedAt *time.Time // last time the card was put in context or written
	ClosedAt   *time.Time // set when the project leaves active/paused
}

// ProjectEntry is one value on a project card, unique per (section, label).
type ProjectEntry struct {
	ID        int64
	ProjectID int64
	UserID    ScopeID
	Section   string
	Label     string
	Value     string
	PrevValue *string // the value this one replaced, if it ever changed
	Source    ProjectSource
	SourceRef string // e.g. the pattern or video a SourceExternal value came from
	Note      string
	Position  int
	CreatedAt time.Time
	UpdatedAt time.Time
}

// ProjectEntryKey addresses an entry within a project.
type ProjectEntryKey struct {
	Section string
	Label   string
}

// Project event operations.
const (
	ProjectOpCreate = "create"
	ProjectOpSet    = "set"
	ProjectOpRemove = "remove"
	ProjectOpStatus = "status"
	ProjectOpHeader = "header"
)

// Project event actors.
const (
	ProjectActorModel     = "model"
	ProjectActorArchivist = "archivist"
)

// ProjectEvent is one append-only change-log row.
type ProjectEvent struct {
	ID        int64
	ProjectID int64
	UserID    ScopeID
	Actor     string
	Op        string
	Section   string
	Label     string
	OldValue  *string
	NewValue  *string
	OldSource *string
	NewSource *string
	Reason    string
	TraceID   *string
	CreatedAt time.Time
}

// ProjectChange is an atomic edit of one card. Nil header pointers leave the
// field unchanged. ExpectedVersion must equal the stored version or the whole
// change is rejected with ErrProjectVersionConflict.
type ProjectChange struct {
	ProjectID       int64
	UserID          ScopeID
	ExpectedVersion int64
	Title           *string
	Summary         *string
	NextStep        *string
	Status          *ProjectStatus
	Upserts         []ProjectEntry // matched on exact (Section, Label)
	Deletes         []ProjectEntryKey
	Events          []ProjectEvent
	At              time.Time
	// KeepUsage leaves last_used_at and updated_at untouched: for system
	// housekeeping (auto-pause) that must not look like the user's activity.
	KeepUsage bool
}

var (
	// ErrProjectNotFound means no project with that id belongs to the scope.
	ErrProjectNotFound = errors.New("project not found")
	// ErrProjectVersionConflict means the card changed since it was read.
	ErrProjectVersionConflict = errors.New("project changed since it was read")
)

var _ ProjectRepository = (*Store)(nil)

const projectColumns = `id, user_id, title, status, summary, next_step, version, created_at, updated_at, last_used_at, closed_at`

func scanProject(scan func(dest ...any) error) (Project, error) {
	var p Project
	var lastUsed, closed sql.NullTime
	if err := scan(&p.ID, &p.UserID, &p.Title, &p.Status, &p.Summary, &p.NextStep, &p.Version,
		&p.CreatedAt, &p.UpdatedAt, &lastUsed, &closed); err != nil {
		return Project{}, err
	}
	if lastUsed.Valid {
		t := lastUsed.Time
		p.LastUsedAt = &t
	}
	if closed.Valid {
		t := closed.Time
		p.ClosedAt = &t
	}
	return p, nil
}

func projectClosed(s ProjectStatus) bool {
	return s == ProjectCompleted || s == ProjectArchived
}

// CreateProject inserts a new project with its initial entries and a create
// event in one transaction. Returns the new project id.
func (s *Store) CreateProject(ctx context.Context, p Project, entries []ProjectEntry, events []ProjectEvent) (int64, error) {
	if p.UserID == "" {
		return 0, errors.New("create project: user id required")
	}
	if strings.TrimSpace(p.Title) == "" {
		return 0, errors.New("create project: title required")
	}
	if p.Status == "" {
		p.Status = ProjectActive
	}
	if !ValidProjectStatus(p.Status) {
		return 0, fmt.Errorf("create project: invalid status %q", p.Status)
	}
	now := p.CreatedAt
	if now.IsZero() {
		now = time.Now()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("create project: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var closedAt any
	if projectClosed(p.Status) {
		closedAt = s.dialect.BindTime(now)
	}
	id, err := s.insertReturningIDTx(tx, `INSERT INTO projects
		(user_id, title, status, summary, next_step, version, created_at, updated_at, last_used_at, closed_at)
		VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?, ?)`, "id",
		p.UserID, p.Title, p.Status, p.Summary, p.NextStep,
		s.dialect.BindTime(now), s.dialect.BindTime(now), s.dialect.BindTime(now), closedAt)
	if err != nil {
		return 0, fmt.Errorf("create project: insert: %w", err)
	}
	for i, e := range entries {
		e.ProjectID = id
		e.UserID = p.UserID
		if e.Position == 0 {
			e.Position = i + 1
		}
		if err := s.insertProjectEntryTx(tx, e, now); err != nil {
			return 0, fmt.Errorf("create project: %w", err)
		}
	}
	for _, ev := range events {
		ev.ProjectID = id
		ev.UserID = p.UserID
		if err := s.insertProjectEventTx(tx, ev, now); err != nil {
			return 0, fmt.Errorf("create project: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("create project: commit: %w", err)
	}
	return id, nil
}

func (s *Store) insertProjectEntryTx(tx *sql.Tx, e ProjectEntry, now time.Time) error {
	if !ValidProjectSource(e.Source) {
		return fmt.Errorf("invalid source %q for %s/%s", e.Source, e.Section, e.Label)
	}
	position := any(e.Position)
	if e.Position == 0 {
		// Append after the current last entry of the project.
		var maxPos sql.NullInt64
		if err := tx.QueryRow(s.rebind(`SELECT MAX(position) FROM project_entries WHERE project_id = ? AND user_id = ?`),
			e.ProjectID, e.UserID).Scan(&maxPos); err != nil {
			return fmt.Errorf("entry position: %w", err)
		}
		position = maxPos.Int64 + 1
	}
	_, err := tx.Exec(s.rebind(`INSERT INTO project_entries
		(project_id, user_id, section, label, value, source, source_ref, note, position, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(project_id, section, label) DO UPDATE SET
			prev_value = CASE WHEN project_entries.value <> excluded.value THEN project_entries.value ELSE project_entries.prev_value END,
			value = excluded.value, source = excluded.source, source_ref = excluded.source_ref,
			note = excluded.note, updated_at = excluded.updated_at`),
		e.ProjectID, e.UserID, e.Section, e.Label, e.Value, e.Source, e.SourceRef, e.Note, position,
		s.dialect.BindTime(now), s.dialect.BindTime(now))
	if err != nil {
		return fmt.Errorf("upsert entry %s/%s: %w", e.Section, e.Label, err)
	}
	return nil
}

func (s *Store) insertProjectEventTx(tx *sql.Tx, ev ProjectEvent, now time.Time) error {
	at := ev.CreatedAt
	if at.IsZero() {
		at = now
	}
	if ev.Actor == "" {
		ev.Actor = ProjectActorModel
	}
	_, err := tx.Exec(s.rebind(`INSERT INTO project_events
		(project_id, user_id, actor, op, section, label, old_value, new_value, old_source, new_source, reason, trace_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		ev.ProjectID, ev.UserID, ev.Actor, ev.Op, ev.Section, ev.Label, ev.OldValue, ev.NewValue,
		ev.OldSource, ev.NewSource, ev.Reason, ev.TraceID, s.dialect.BindTime(at))
	if err != nil {
		return fmt.Errorf("insert event: %w", err)
	}
	return nil
}

// ApplyProjectChange applies an edit atomically under an optimistic lock and
// returns the new version.
func (s *Store) ApplyProjectChange(ctx context.Context, ch ProjectChange) (int64, error) {
	if ch.UserID == "" || ch.ProjectID <= 0 {
		return 0, errors.New("apply project change: user id and project id required")
	}
	if ch.Status != nil && !ValidProjectStatus(*ch.Status) {
		return 0, fmt.Errorf("apply project change: invalid status %q", *ch.Status)
	}
	now := ch.At
	if now.IsZero() {
		now = time.Now()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("apply project change: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var version int64
	var status ProjectStatus
	err = tx.QueryRow(s.rebind(`SELECT version, status FROM projects WHERE id = ? AND user_id = ?`),
		ch.ProjectID, ch.UserID).Scan(&version, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrProjectNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("apply project change: lookup: %w", err)
	}
	if version != ch.ExpectedVersion {
		return 0, ErrProjectVersionConflict
	}

	for _, key := range ch.Deletes {
		if _, err := tx.Exec(s.rebind(`DELETE FROM project_entries
			WHERE project_id = ? AND user_id = ? AND section = ? AND label = ?`),
			ch.ProjectID, ch.UserID, key.Section, key.Label); err != nil {
			return 0, fmt.Errorf("apply project change: delete %s/%s: %w", key.Section, key.Label, err)
		}
	}
	for _, e := range ch.Upserts {
		e.ProjectID = ch.ProjectID
		e.UserID = ch.UserID
		if err := s.insertProjectEntryTx(tx, e, now); err != nil {
			return 0, fmt.Errorf("apply project change: %w", err)
		}
	}

	newStatus := status
	if ch.Status != nil {
		newStatus = *ch.Status
	}
	// closed_at follows the status: set on the first move to a closed state,
	// cleared when a closed project is reopened.
	closedExpr := "closed_at"
	var closedArgs []any
	switch {
	case projectClosed(newStatus) && !projectClosed(status):
		closedExpr = "?"
		closedArgs = []any{s.dialect.BindTime(now)}
	case !projectClosed(newStatus):
		closedExpr = "NULL"
	}

	args := []any{}
	set := []string{"version = version + 1", "closed_at = " + closedExpr}
	args = append(args, closedArgs...)
	if !ch.KeepUsage {
		set = append(set, "updated_at = ?", "last_used_at = ?")
		args = append(args, s.dialect.BindTime(now), s.dialect.BindTime(now))
	}
	if ch.Title != nil {
		set = append(set, "title = ?")
		args = append(args, *ch.Title)
	}
	if ch.Summary != nil {
		set = append(set, "summary = ?")
		args = append(args, *ch.Summary)
	}
	if ch.NextStep != nil {
		set = append(set, "next_step = ?")
		args = append(args, *ch.NextStep)
	}
	if ch.Status != nil {
		set = append(set, "status = ?")
		args = append(args, *ch.Status)
	}
	args = append(args, ch.ProjectID, ch.UserID, ch.ExpectedVersion)
	res, err := tx.Exec(s.rebind(`UPDATE projects SET `+strings.Join(set, ", ")+
		` WHERE id = ? AND user_id = ? AND version = ?`), args...)
	if err != nil {
		return 0, fmt.Errorf("apply project change: update header: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return 0, ErrProjectVersionConflict
	}

	for _, ev := range ch.Events {
		ev.ProjectID = ch.ProjectID
		ev.UserID = ch.UserID
		if err := s.insertProjectEventTx(tx, ev, now); err != nil {
			return 0, fmt.Errorf("apply project change: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("apply project change: commit: %w", err)
	}
	return version + 1, nil
}

// GetProject returns one project of the scope, or ErrProjectNotFound.
func (s *Store) GetProject(ctx context.Context, userID ScopeID, projectID int64) (*Project, error) {
	row := s.queryRowContext(ctx, `SELECT `+projectColumns+` FROM projects WHERE id = ? AND user_id = ?`, projectID, userID)
	p, err := scanProject(row.Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProjectNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get project: %w", err)
	}
	return &p, nil
}

// ListProjects returns the scope's projects in the given states (all states
// when none are given), most recently updated first.
func (s *Store) ListProjects(ctx context.Context, userID ScopeID, statuses ...ProjectStatus) ([]Project, error) {
	if userID == "" {
		return nil, errors.New("list projects: user id required")
	}
	query := `SELECT ` + projectColumns + ` FROM projects WHERE user_id = ?`
	args := []any{userID}
	if len(statuses) > 0 {
		marks := make([]string, len(statuses))
		for i, st := range statuses {
			marks[i] = "?"
			args = append(args, st)
		}
		query += ` AND status IN (` + strings.Join(marks, ", ") + `)`
	}
	query += ` ORDER BY updated_at DESC, id DESC`

	rows, err := s.queryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list projects: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []Project
	for rows.Next() {
		p, err := scanProject(rows.Scan)
		if err != nil {
			return nil, fmt.Errorf("list projects: scan: %w", err)
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// GetProjectEntries returns a project's entries in card order.
func (s *Store) GetProjectEntries(ctx context.Context, userID ScopeID, projectID int64) ([]ProjectEntry, error) {
	rows, err := s.queryContext(ctx, `SELECT id, project_id, user_id, section, label, value, prev_value, source, source_ref, note, position, created_at, updated_at
		FROM project_entries WHERE user_id = ? AND project_id = ? ORDER BY position, id`, userID, projectID)
	if err != nil {
		return nil, fmt.Errorf("get project entries: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ProjectEntry
	for rows.Next() {
		var e ProjectEntry
		if err := rows.Scan(&e.ID, &e.ProjectID, &e.UserID, &e.Section, &e.Label, &e.Value, &e.PrevValue, &e.Source,
			&e.SourceRef, &e.Note, &e.Position, &e.CreatedAt, &e.UpdatedAt); err != nil {
			return nil, fmt.Errorf("get project entries: scan: %w", err)
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// GetProjectEvents returns a project's change log, newest first.
func (s *Store) GetProjectEvents(ctx context.Context, userID ScopeID, projectID int64, limit int) ([]ProjectEvent, error) {
	if limit <= 0 {
		limit = 100
	}
	rows, err := s.queryContext(ctx, `SELECT id, project_id, user_id, actor, op, section, label, old_value, new_value,
		old_source, new_source, reason, trace_id, created_at
		FROM project_events WHERE user_id = ? AND project_id = ? ORDER BY id DESC LIMIT ?`, userID, projectID, limit)
	if err != nil {
		return nil, fmt.Errorf("get project events: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []ProjectEvent
	for rows.Next() {
		var ev ProjectEvent
		if err := rows.Scan(&ev.ID, &ev.ProjectID, &ev.UserID, &ev.Actor, &ev.Op, &ev.Section, &ev.Label,
			&ev.OldValue, &ev.NewValue, &ev.OldSource, &ev.NewSource, &ev.Reason, &ev.TraceID, &ev.CreatedAt); err != nil {
			return nil, fmt.Errorf("get project events: scan: %w", err)
		}
		out = append(out, ev)
	}
	return out, rows.Err()
}

// TouchProjects stamps last_used_at on the given projects of the scope. It
// does not bump version: being read is not a change.
func (s *Store) TouchProjects(ctx context.Context, userID ScopeID, projectIDs []int64, at time.Time) error {
	if len(projectIDs) == 0 {
		return nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	query, args, err := ExpandIn(`UPDATE projects SET last_used_at = ? WHERE user_id = ? AND id IN (?)`,
		s.dialect.BindTime(at), userID, projectIDs)
	if err != nil {
		return fmt.Errorf("touch projects: %w", err)
	}
	if _, err := s.execContext(ctx, query, args...); err != nil {
		return fmt.Errorf("touch projects: %w", err)
	}
	return nil
}

// DeleteProject removes a project with its entries and change log.
func (s *Store) DeleteProject(ctx context.Context, userID ScopeID, projectID int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("delete project: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(s.rebind(`DELETE FROM projects WHERE id = ? AND user_id = ?`), projectID, userID)
	if err != nil {
		return fmt.Errorf("delete project: %w", err)
	}
	if n, err := res.RowsAffected(); err == nil && n == 0 {
		return ErrProjectNotFound
	}
	for _, table := range []string{"project_entries", "project_events"} {
		if _, err := tx.Exec(s.rebind(`DELETE FROM `+table+` WHERE project_id = ? AND user_id = ?`), projectID, userID); err != nil {
			return fmt.Errorf("delete project: %s: %w", table, err)
		}
	}
	return tx.Commit()
}

// deleteAllProjectsTx removes every project row of the scope (user reset).
func (s *Store) deleteAllProjectsTx(tx *sql.Tx, userID ScopeID) error {
	for _, table := range []string{"project_events", "project_entries", "projects"} {
		if _, err := tx.Exec(s.rebind(`DELETE FROM `+table+` WHERE user_id = ?`), userID); err != nil {
			return fmt.Errorf("delete %s: %w", table, err)
		}
	}
	return nil
}
