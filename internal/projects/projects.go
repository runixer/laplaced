// Package projects keeps project cards: the structured state of a user's
// ongoing efforts — a sweater, a renovation, a training plan, a treatment
// course, a purchase being chosen.
//
// A card is a header (title, status, one-line summary, next step) plus
// entries grouped in free-form sections. Every entry records its provenance:
// the user's own value, a value taken from a third-party source (a pattern
// author, a video, a website), a computed value, or a decision agreed in
// conversation. The card exists to stop three observed failures: answering
// with a source's number instead of the user's own, re-deciding a settled
// value between turns, and mixing up two projects of the same domain.
//
// The chat model edits cards through the manage_project tool (see Apply);
// the change log keeps every superseded value. Rendering for the model's
// context lives in render.go.
package projects

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/storage"
)

// Field length caps (runes). They keep one card small enough to ride in every
// relevant turn; the total card size is capped separately by config.
const (
	maxTitleRunes   = 80
	maxSummaryRunes = 240
	maxNextRunes    = 300
	maxSectionRunes = 40
	maxLabelRunes   = 80
	maxValueRunes   = 400
	maxRefRunes     = 120
	maxNoteRunes    = 300
	maxReasonRunes  = 300
	maxSetPerCall   = 25
	// maxPausedListed bounds how many paused projects are listed in context
	// and offered to retrieval, most recently used first.
	maxPausedListed = 6
)

// ActorSystem marks automatic lifecycle changes (auto-pause).
const ActorSystem = "system"

// Card is a project with its entries.
type Card struct {
	Project storage.Project
	Entries []storage.ProjectEntry
}

// Service implements project-card operations on top of the repository.
type Service struct {
	repo   storage.ProjectRepository
	cfg    config.ProjectsConfig
	logger *slog.Logger
	now    func() time.Time
}

// NewService creates a project service.
func NewService(repo storage.ProjectRepository, cfg config.ProjectsConfig, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{repo: repo, cfg: cfg, logger: logger.With("component", "projects"), now: time.Now}
}

// SetClock overrides the time source (tests).
func (s *Service) SetClock(now func() time.Time) { s.now = now }

// Open returns the projects worth showing the model: every active project and
// the most recently used paused ones, active first. Active projects untouched
// for longer than stale_after are auto-paused first, so abandoned efforts
// (a job search that faded out) stop crowding the context.
func (s *Service) Open(ctx context.Context, userID storage.ScopeID) ([]storage.Project, error) {
	list, err := s.repo.ListProjects(ctx, userID, storage.ProjectActive, storage.ProjectPaused)
	if err != nil {
		return nil, err
	}
	list = s.autoPause(ctx, userID, list)

	var active, paused []storage.Project
	for _, p := range list {
		if p.Status == storage.ProjectActive {
			active = append(active, p)
		} else {
			paused = append(paused, p)
		}
	}
	byUse := func(ps []storage.Project) {
		sort.SliceStable(ps, func(i, j int) bool { return lastUse(ps[i]).After(lastUse(ps[j])) })
	}
	byUse(active)
	byUse(paused)
	if len(paused) > maxPausedListed {
		paused = paused[:maxPausedListed]
	}
	return append(active, paused...), nil
}

func lastUse(p storage.Project) time.Time {
	t := p.UpdatedAt
	if p.LastUsedAt != nil && p.LastUsedAt.After(t) {
		t = *p.LastUsedAt
	}
	return t
}

func (s *Service) autoPause(ctx context.Context, userID storage.ScopeID, list []storage.Project) []storage.Project {
	staleAfter := s.cfg.GetStaleAfter()
	if staleAfter <= 0 {
		return list
	}
	now := s.now()
	for i, p := range list {
		if p.Status != storage.ProjectActive || now.Sub(lastUse(p)) < staleAfter {
			continue
		}
		paused := storage.ProjectPaused
		days := int(now.Sub(lastUse(p)).Hours() / 24)
		reason := fmt.Sprintf("auto-paused: untouched for %d days", days)
		v, err := s.repo.ApplyProjectChange(ctx, storage.ProjectChange{
			ProjectID: p.ID, UserID: userID, ExpectedVersion: p.Version, Status: &paused, At: now, KeepUsage: true,
			Events: []storage.ProjectEvent{{Actor: ActorSystem, Op: storage.ProjectOpStatus,
				OldValue: ptr(string(p.Status)), NewValue: ptr(string(paused)), Reason: reason}},
		})
		if err != nil {
			s.logger.Warn("auto-pause failed", "user_id", userID, "project_id", p.ID, "error", err)
			continue
		}
		list[i].Status = paused
		list[i].Version = v
		s.logger.Info("project auto-paused", "user_id", userID, "project_id", p.ID, "days", days)
	}
	return list
}

// Card loads one project with its entries.
func (s *Service) Card(ctx context.Context, userID storage.ScopeID, projectID int64) (*Card, error) {
	p, err := s.repo.GetProject(ctx, userID, projectID)
	if err != nil {
		return nil, err
	}
	entries, err := s.repo.GetProjectEntries(ctx, userID, projectID)
	if err != nil {
		return nil, err
	}
	return &Card{Project: *p, Entries: entries}, nil
}

// Cards loads several cards, skipping ids that do not belong to the scope.
func (s *Service) Cards(ctx context.Context, userID storage.ScopeID, ids []int64) []Card {
	var out []Card
	for _, id := range ids {
		c, err := s.Card(ctx, userID, id)
		if err != nil {
			if !errors.Is(err, storage.ErrProjectNotFound) {
				s.logger.Warn("failed to load project card", "user_id", userID, "project_id", id, "error", err)
			}
			continue
		}
		out = append(out, *c)
	}
	return out
}

// Touch records that the cards were put in context.
func (s *Service) Touch(ctx context.Context, userID storage.ScopeID, ids []int64) {
	if err := s.repo.TouchProjects(ctx, userID, ids, s.now()); err != nil {
		s.logger.Warn("failed to touch projects", "user_id", userID, "error", err)
	}
}

// SelectForContext picks which full cards ride in a turn: the reranker's
// choice first, then projects used earlier in the active session (since
// sessionStart) so a card does not vanish mid-discussion when retrieval
// misses or falls back. Only open projects qualify; the result is capped at
// max_cards_in_context.
func (s *Service) SelectForContext(open []storage.Project, selected []int64, sessionStart time.Time) []int64 {
	limit := s.cfg.GetMaxCardsInContext()
	openSet := make(map[int64]bool, len(open))
	for _, p := range open {
		openSet[p.ID] = true
	}
	var out []int64
	seen := map[int64]bool{}
	add := func(id int64) {
		if len(out) < limit && openSet[id] && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, id := range selected {
		add(id)
	}
	if !sessionStart.IsZero() {
		for _, p := range open {
			if p.LastUsedAt != nil && !p.LastUsedAt.Before(sessionStart) {
				add(p.ID)
			}
		}
	}
	return out
}

func ptr(s string) *string { return &s }

// normKey folds a section or label for matching: case, surrounding space and
// inner whitespace runs are ignored, so "Gauge " and "gauge" are one key.
func normKey(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(s), " "))
}

func clean(s string) string { return strings.Join(strings.Fields(s), " ") }

func tooLong(s string, n int) bool { return utf8.RuneCountInString(s) > n }
