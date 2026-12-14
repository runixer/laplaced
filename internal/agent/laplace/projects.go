package laplace

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"

	"github.com/runixer/laplaced/internal/agent/reranker"
	"github.com/runixer/laplaced/internal/projects"
	"github.com/runixer/laplaced/internal/storage"
)

// loadOpenProjects returns the user's open projects and the start of the
// active session (the first unprocessed message), which decides which cards
// carry over from earlier turns. Nil when project cards are off.
func (l *Laplace) loadOpenProjects(ctx context.Context, userID storage.ScopeID, session []storage.Message) ([]storage.Project, time.Time) {
	if l.projects == nil || !l.cfg.ProjectsActive() {
		return nil, time.Time{}
	}
	open, err := l.projects.Open(ctx, userID)
	if err != nil {
		l.logger.Warn("failed to load open projects", "user_id", userID, "error", err)
		return nil, time.Time{}
	}
	var sessionStart time.Time
	if len(session) > 0 {
		sessionStart = session[0].CreatedAt
	}
	return open, sessionStart
}

// projectCandidates turns open projects into reranker candidates, marking
// the ones already used in this session.
func projectCandidates(open []storage.Project, sessionStart time.Time) []reranker.ProjectCandidate {
	if len(open) == 0 {
		return nil
	}
	out := make([]reranker.ProjectCandidate, 0, len(open))
	for _, p := range open {
		out = append(out, reranker.ProjectCandidate{
			ProjectID: p.ID,
			Project:   p,
			IsSession: usedInSession(p, sessionStart),
		})
	}
	return out
}

func usedInSession(p storage.Project, sessionStart time.Time) bool {
	return !sessionStart.IsZero() && p.LastUsedAt != nil && !p.LastUsedAt.Before(sessionStart)
}

// renderProjects picks the cards for this turn, renders the project block
// and records the cards as used.
func (l *Laplace) renderProjects(ctx context.Context, data *ContextData, open []storage.Project, selected []int64, sessionStart time.Time) {
	if len(open) == 0 {
		return
	}
	ids := l.projects.SelectForContext(open, selected, sessionStart)
	cards := l.projects.Cards(ctx, data.UserID, ids)
	data.ProjectsContext = projects.RenderContext(open, cards)
	data.ProjectCardIDs = nil
	for _, c := range cards {
		data.ProjectCardIDs = append(data.ProjectCardIDs, c.Project.ID)
	}
	if len(data.ProjectCardIDs) > 0 {
		l.projects.Touch(ctx, data.UserID, data.ProjectCardIDs)
	}
	trace.SpanFromContext(ctx).SetAttributes(
		attribute.Int("laplace.projects_open", len(open)),
		attribute.Int64Slice("laplace.project_cards", data.ProjectCardIDs),
		attribute.Int("laplace.projects_context_chars", len([]rune(data.ProjectsContext))),
	)
}
