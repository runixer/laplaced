package projects

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/runixer/laplaced/internal/storage"
)

// Actions of the manage_project tool.
const (
	ActionCreate = "create"
	ActionUpdate = "update"
	ActionGet    = "get"
	ActionList   = "list"
)

// EntryInput is one value to set on a card.
type EntryInput struct {
	Section   string `json:"section"`
	Label     string `json:"label"`
	Value     string `json:"value"`
	Source    string `json:"source"`
	SourceRef string `json:"source_ref"`
	Note      string `json:"note"`
}

// EntryKeyInput addresses an entry to remove.
type EntryKeyInput struct {
	Section string `json:"section"`
	Label   string `json:"label"`
}

// Operation is one manage_project call.
type Operation struct {
	Action    string          `json:"action"`
	ProjectID int64           `json:"project_id"`
	Title     *string         `json:"title"`
	Summary   *string         `json:"summary"`
	NextStep  *string         `json:"next_step"`
	Status    *string         `json:"status"`
	Set       []EntryInput    `json:"set"`
	Remove    []EntryKeyInput `json:"remove"`
	Reason    string          `json:"reason"`
}

// Result is the outcome of an operation.
type Result struct {
	ProjectID int64
	Text      string   // what the model reads back
	Changes   []string // one line per applied change (telemetry, tests)
}

// UserError is a rejected operation whose message is meant for the model:
// it explains what to do instead, and the turn goes on.
type UserError struct{ Msg string }

func (e *UserError) Error() string { return e.Msg }

func reject(format string, args ...any) error {
	return &UserError{Msg: fmt.Sprintf(format, args...)}
}

// Apply executes one manage_project operation on behalf of actor.
func (s *Service) Apply(ctx context.Context, userID storage.ScopeID, actor string, op Operation) (*Result, error) {
	switch strings.ToLower(strings.TrimSpace(op.Action)) {
	case ActionCreate:
		return s.create(ctx, userID, actor, op)
	case ActionUpdate:
		return s.update(ctx, userID, actor, op)
	case ActionGet:
		return s.get(ctx, userID, op)
	case ActionList:
		return s.list(ctx, userID)
	default:
		return nil, reject("unknown action %q: use create, update, get or list", op.Action)
	}
}

func (s *Service) get(ctx context.Context, userID storage.ScopeID, op Operation) (*Result, error) {
	if op.ProjectID <= 0 {
		return nil, reject("project_id is required for get")
	}
	card, err := s.Card(ctx, userID, op.ProjectID)
	if errors.Is(err, storage.ErrProjectNotFound) {
		return nil, reject("Project:%d not found; call list to see the user's projects", op.ProjectID)
	}
	if err != nil {
		return nil, err
	}
	s.Touch(ctx, userID, []int64{op.ProjectID})
	return &Result{ProjectID: op.ProjectID, Text: s.renderWithUsage(*card)}, nil
}

func (s *Service) list(ctx context.Context, userID storage.ScopeID) (*Result, error) {
	all, err := s.repo.ListProjects(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(all) == 0 {
		return &Result{Text: "The user has no projects yet."}, nil
	}
	var b strings.Builder
	b.WriteString("All projects of the user (call get with project_id for the full card):\n")
	for _, p := range all {
		b.WriteString(IndexLine(p))
		b.WriteByte('\n')
	}
	return &Result{Text: b.String()}, nil
}

func (s *Service) create(ctx context.Context, userID storage.ScopeID, actor string, op Operation) (*Result, error) {
	title := ""
	if op.Title != nil {
		title = clean(*op.Title)
	}
	if title == "" {
		return nil, reject("title is required for create")
	}
	if tooLong(title, maxTitleRunes) {
		return nil, reject("title is longer than %d characters; use a short name the user would recognize", maxTitleRunes)
	}
	status := storage.ProjectActive
	if op.Status != nil && strings.TrimSpace(*op.Status) != "" {
		status = storage.ProjectStatus(strings.ToLower(strings.TrimSpace(*op.Status)))
		if status != storage.ProjectActive && status != storage.ProjectPaused {
			return nil, reject("a new project starts as active or paused, not %q", status)
		}
	}
	summary, next, err := headerText(op)
	if err != nil {
		return nil, err
	}

	existing, err := s.repo.ListProjects(ctx, userID, storage.ProjectActive, storage.ProjectPaused)
	if err != nil {
		return nil, err
	}
	activeCount := 0
	for _, p := range existing {
		if normKey(p.Title) == normKey(title) {
			return nil, reject("Project:%d %q already exists; update it instead of creating a duplicate", p.ID, p.Title)
		}
		if p.Status == storage.ProjectActive {
			activeCount++
		}
	}
	if status == storage.ProjectActive && activeCount >= s.cfg.GetMaxActive() {
		return nil, reject("the user already has %d active projects (the limit); ask which one to pause or complete, or create this one as paused", activeCount)
	}
	if len(op.Remove) > 0 {
		return nil, reject("remove is not allowed on create")
	}

	entries, changes, events, err := s.planEntries(nil, op.Set, actor, op.Reason)
	if err != nil {
		return nil, err
	}
	p := storage.Project{UserID: userID, Title: title, Status: status, CreatedAt: s.now()}
	if summary != nil {
		p.Summary = *summary
	}
	if next != nil {
		p.NextStep = *next
	}
	card := Card{Project: p, Entries: entries}
	if err := s.checkSize(card); err != nil {
		return nil, err
	}
	events = append([]storage.ProjectEvent{{Actor: actor, Op: storage.ProjectOpCreate, NewValue: ptr(title), Reason: clip(op.Reason, maxReasonRunes)}}, events...)
	id, err := s.repo.CreateProject(ctx, p, entries, events)
	if err != nil {
		return nil, err
	}
	card.Project.ID = id
	s.logger.Info("project created", "user_id", userID, "project_id", id, "entries", len(entries), "actor", actor)
	return &Result{
		ProjectID: id,
		Changes:   append([]string{"created"}, changes...),
		Text: fmt.Sprintf("Created Project:%d %q (%s) with %d entries. Tell the user in one short line that you started this project card.\n%s",
			id, title, status, len(entries), s.usageLine(card)),
	}, nil
}

func (s *Service) update(ctx context.Context, userID storage.ScopeID, actor string, op Operation) (*Result, error) {
	if op.ProjectID <= 0 {
		return nil, reject("project_id is required for update (Project:N from the project list)")
	}
	card, err := s.Card(ctx, userID, op.ProjectID)
	if errors.Is(err, storage.ErrProjectNotFound) {
		return nil, reject("Project:%d not found; call list to see the user's projects", op.ProjectID)
	}
	if err != nil {
		return nil, err
	}
	p := card.Project
	ch := storage.ProjectChange{ProjectID: p.ID, UserID: userID, ExpectedVersion: p.Version, At: s.now()}
	var changes []string
	var events []storage.ProjectEvent
	reason := clip(op.Reason, maxReasonRunes)

	if op.Title != nil {
		title := clean(*op.Title)
		if title == "" || tooLong(title, maxTitleRunes) {
			return nil, reject("title must be 1..%d characters", maxTitleRunes)
		}
		if title != p.Title {
			if normKey(title) != normKey(p.Title) {
				open, err := s.repo.ListProjects(ctx, userID, storage.ProjectActive, storage.ProjectPaused)
				if err != nil {
					return nil, err
				}
				for _, other := range open {
					if other.ID != p.ID && normKey(other.Title) == normKey(title) {
						return nil, reject("Project:%d is already called %q; pick a distinct title", other.ID, other.Title)
					}
				}
			}
			ch.Title = &title
			changes = append(changes, fmt.Sprintf("title: %q → %q", p.Title, title))
			events = append(events, storage.ProjectEvent{Actor: actor, Op: storage.ProjectOpHeader, Label: "title",
				OldValue: ptr(p.Title), NewValue: ptr(title), Reason: reason})
			p.Title = title
		}
	}
	summary, next, err := headerText(op)
	if err != nil {
		return nil, err
	}
	if summary != nil && *summary != p.Summary {
		ch.Summary = summary
		changes = append(changes, "summary updated")
		events = append(events, storage.ProjectEvent{Actor: actor, Op: storage.ProjectOpHeader, Label: "summary",
			OldValue: ptr(p.Summary), NewValue: summary, Reason: reason})
		p.Summary = *summary
	}
	if next != nil && *next != p.NextStep {
		ch.NextStep = next
		changes = append(changes, fmt.Sprintf("next step: %s", *next))
		events = append(events, storage.ProjectEvent{Actor: actor, Op: storage.ProjectOpHeader, Label: "next_step",
			OldValue: ptr(p.NextStep), NewValue: next, Reason: reason})
		p.NextStep = *next
	}
	if op.Status != nil && strings.TrimSpace(*op.Status) != "" {
		st := storage.ProjectStatus(strings.ToLower(strings.TrimSpace(*op.Status)))
		if !storage.ValidProjectStatus(st) {
			return nil, reject("unknown status %q: use active, paused, completed or archived", st)
		}
		if st != p.Status {
			if st == storage.ProjectActive {
				open, err := s.repo.ListProjects(ctx, userID, storage.ProjectActive)
				if err != nil {
					return nil, err
				}
				if len(open) >= s.cfg.GetMaxActive() {
					return nil, reject("the user already has %d active projects (the limit); pause or complete one first", len(open))
				}
			}
			ch.Status = &st
			changes = append(changes, fmt.Sprintf("status: %s → %s", p.Status, st))
			events = append(events, storage.ProjectEvent{Actor: actor, Op: storage.ProjectOpStatus,
				OldValue: ptr(string(p.Status)), NewValue: ptr(string(st)), Reason: reason})
			p.Status = st
		}
	}

	// Removals. Removing a key and setting it again in the same call would
	// skip the provenance checks (and lose prev_value), so it is refused:
	// changing a value is a plain set.
	setKeys := map[string]bool{}
	for _, in := range op.Set {
		setKeys[normKey(in.Section)+"\x00"+normKey(in.Label)] = true
	}
	entries := append([]storage.ProjectEntry(nil), card.Entries...)
	for _, k := range op.Remove {
		idx := findEntry(entries, k.Section, k.Label)
		if idx < 0 {
			return nil, reject("cannot remove %q / %q: no such entry on Project:%d", k.Section, k.Label, p.ID)
		}
		e := entries[idx]
		if setKeys[normKey(e.Section)+"\x00"+normKey(e.Label)] {
			return nil, reject("%q / %q is both removed and set; to change a value just set it", e.Section, e.Label)
		}
		if guardedSource(e.Source) && strings.TrimSpace(reason) == "" {
			return nil, reject("%q / %q is %s (%q). Removing it needs a reason: is it really obsolete?",
				e.Section, e.Label, sourceWord(e.Source), e.Value)
		}
		ch.Deletes = append(ch.Deletes, storage.ProjectEntryKey{Section: e.Section, Label: e.Label})
		changes = append(changes, fmt.Sprintf("removed %s / %s (was %s)", e.Section, e.Label, e.Value))
		events = append(events, storage.ProjectEvent{Actor: actor, Op: storage.ProjectOpRemove, Section: e.Section, Label: e.Label,
			OldValue: ptr(e.Value), OldSource: ptr(string(e.Source)), Reason: reason})
		entries = append(entries[:idx], entries[idx+1:]...)
	}

	upserts, setChanges, setEvents, err := s.planEntries(entries, op.Set, actor, op.Reason)
	if err != nil {
		return nil, err
	}
	ch.Upserts = upserts
	changes = append(changes, setChanges...)
	events = append(events, setEvents...)
	ch.Events = events

	if len(changes) == 0 {
		return &Result{ProjectID: p.ID, Text: fmt.Sprintf("No changes: Project:%d already holds these values.", p.ID)}, nil
	}
	updated := Card{Project: p, Entries: mergeEntries(entries, upserts)}
	if err := s.checkSize(updated); err != nil {
		return nil, err
	}
	if _, err := s.repo.ApplyProjectChange(ctx, ch); err != nil {
		if errors.Is(err, storage.ErrProjectVersionConflict) {
			return nil, reject("Project:%d changed while this update was prepared; call get and retry", p.ID)
		}
		return nil, err
	}
	s.logger.Info("project updated", "user_id", userID, "project_id", p.ID, "changes", len(changes), "actor", actor)
	return &Result{
		ProjectID: p.ID,
		Changes:   changes,
		Text:      fmt.Sprintf("Updated Project:%d %q:\n- %s\n%s", p.ID, p.Title, strings.Join(changes, "\n- "), s.usageLine(updated)),
	}, nil
}

// planEntries validates the set list against the current entries and returns
// the upserts, human-readable changes and events. It enforces the provenance
// rules that motivate the feature:
//   - a value the user gave (or that was agreed) cannot be silently replaced
//     by a number from a third-party source — the source's value goes under
//     its own label;
//   - changing a user or agreed value needs a reason, which lands in the log.
func (s *Service) planEntries(current []storage.ProjectEntry, set []EntryInput, actor, reason string) ([]storage.ProjectEntry, []string, []storage.ProjectEvent, error) {
	if len(set) > maxSetPerCall {
		return nil, nil, nil, reject("too many entries in one call (%d > %d); keep the card to what matters", len(set), maxSetPerCall)
	}
	reason = clip(reason, maxReasonRunes)
	var upserts []storage.ProjectEntry
	var changes []string
	var events []storage.ProjectEvent
	planned := map[string]int{} // normalized key -> index in upserts

	for _, in := range set {
		e, err := validateEntry(in)
		if err != nil {
			return nil, nil, nil, err
		}
		key := normKey(e.Section) + "\x00" + normKey(e.Label)
		if _, dup := planned[key]; dup {
			return nil, nil, nil, reject("%q / %q is set twice in one call", e.Section, e.Label)
		}

		idx := findEntry(current, e.Section, e.Label)
		if idx < 0 {
			// New entry: reuse the spelling of an existing section if any.
			e.Section = canonicalSection(current, upserts, e.Section)
			upserts = append(upserts, e)
			planned[key] = len(upserts) - 1
			changes = append(changes, fmt.Sprintf("%s / %s = %s [%s]", e.Section, e.Label, e.Value, sourceTag(e)))
			events = append(events, storage.ProjectEvent{Actor: actor, Op: storage.ProjectOpSet, Section: e.Section, Label: e.Label,
				NewValue: ptr(e.Value), NewSource: ptr(string(e.Source)), Reason: reason})
			continue
		}

		old := current[idx]
		e.Section, e.Label = old.Section, old.Label // keep stored spelling: it is the unique key
		valueChanged := old.Value != e.Value
		sourceChanged := old.Source != e.Source
		if (valueChanged || sourceChanged) && old.Source == storage.SourceUser && e.Source == storage.SourceExternal {
			return nil, nil, nil, reject("%q / %q holds the user's own value %q; a value from %s must not replace it. Store it under its own label (for example %q).",
				old.Section, old.Label, old.Value, refOr(e.SourceRef, "a source"), old.Label+" ("+refOr(e.SourceRef, "source")+")")
		}
		if (valueChanged || sourceChanged) && guardedSource(old.Source) && strings.TrimSpace(reason) == "" {
			return nil, nil, nil, reject("%q / %q is %s (%q). Changing it needs a reason: did the user re-measure or re-decide? Pass reason, or ask the user if unsure.",
				old.Section, old.Label, sourceWord(old.Source), old.Value)
		}
		if !valueChanged && old.Source == e.Source && old.SourceRef == e.SourceRef && old.Note == e.Note {
			continue
		}
		upserts = append(upserts, e)
		planned[key] = len(upserts) - 1
		if valueChanged {
			changes = append(changes, fmt.Sprintf("%s / %s: %s → %s [%s]", e.Section, e.Label, old.Value, e.Value, sourceTag(e)))
		} else {
			changes = append(changes, fmt.Sprintf("%s / %s: provenance or note updated [%s]", e.Section, e.Label, sourceTag(e)))
		}
		events = append(events, storage.ProjectEvent{Actor: actor, Op: storage.ProjectOpSet, Section: e.Section, Label: e.Label,
			OldValue: ptr(old.Value), NewValue: ptr(e.Value), OldSource: ptr(string(old.Source)), NewSource: ptr(string(e.Source)), Reason: reason})
	}

	if total := countAfter(current, upserts); total > s.cfg.GetMaxEntries() {
		return nil, nil, nil, reject("the card would have %d entries (limit %d); remove outdated ones or merge related values", total, s.cfg.GetMaxEntries())
	}
	return upserts, changes, events, nil
}

func validateEntry(in EntryInput) (storage.ProjectEntry, error) {
	e := storage.ProjectEntry{
		Section:   clean(in.Section),
		Label:     clean(in.Label),
		Value:     clean(in.Value),
		Source:    storage.ProjectSource(strings.ToLower(strings.TrimSpace(in.Source))),
		SourceRef: clean(in.SourceRef),
		Note:      clean(in.Note),
	}
	switch {
	case e.Section == "" || e.Label == "" || e.Value == "":
		return e, reject("every entry needs section, label and value")
	case tooLong(e.Section, maxSectionRunes):
		return e, reject("section %q is longer than %d characters", e.Section, maxSectionRunes)
	case tooLong(e.Label, maxLabelRunes):
		return e, reject("label %q is longer than %d characters", e.Label, maxLabelRunes)
	case tooLong(e.Value, maxValueRunes):
		return e, reject("value of %q is longer than %d characters; store the essentials, not prose", e.Label, maxValueRunes)
	case tooLong(e.SourceRef, maxRefRunes) || tooLong(e.Note, maxNoteRunes):
		return e, reject("source_ref or note of %q is too long", e.Label)
	case !storage.ValidProjectSource(e.Source):
		return e, reject("source of %q must be one of user, source, computed, agreed", e.Label)
	case e.Source == storage.SourceExternal && e.SourceRef == "":
		return e, reject("%q comes from a source: name it in source_ref (pattern, video, site, author)", e.Label)
	}
	return e, nil
}

func headerText(op Operation) (summary, next *string, err error) {
	if op.Summary != nil {
		v := clean(*op.Summary)
		if tooLong(v, maxSummaryRunes) {
			return nil, nil, reject("summary is longer than %d characters; one line: what it is and where it stands", maxSummaryRunes)
		}
		summary = &v
	}
	if op.NextStep != nil {
		v := clean(*op.NextStep)
		if tooLong(v, maxNextRunes) {
			return nil, nil, reject("next_step is longer than %d characters", maxNextRunes)
		}
		next = &v
	}
	return summary, next, nil
}

func (s *Service) checkSize(c Card) error {
	limit := s.cfg.GetMaxCardChars()
	if n := cardChars(c); n > limit {
		// Models trim to just around the number they are given and miss by a
		// few characters, so ask for a margin.
		cut := n - limit + limit/10
		return reject("the card would be %d characters (limit %d); cut at least %d characters: remove outdated entries, merge related values, shorten or drop notes, then resend the whole call", n, limit, cut)
	}
	return nil
}

func findEntry(entries []storage.ProjectEntry, section, label string) int {
	ns, nl := normKey(section), normKey(label)
	for i, e := range entries {
		if normKey(e.Section) == ns && normKey(e.Label) == nl {
			return i
		}
	}
	return -1
}

func canonicalSection(current, planned []storage.ProjectEntry, section string) string {
	n := normKey(section)
	for _, list := range [][]storage.ProjectEntry{current, planned} {
		for _, e := range list {
			if normKey(e.Section) == n {
				return e.Section
			}
		}
	}
	return section
}

// mergeEntries returns current with upserts applied, in card order.
func mergeEntries(current, upserts []storage.ProjectEntry) []storage.ProjectEntry {
	out := append([]storage.ProjectEntry(nil), current...)
	for _, u := range upserts {
		if i := findEntry(out, u.Section, u.Label); i >= 0 {
			prev := out[i].Value
			pos := out[i].Position
			out[i] = u
			out[i].Position = pos
			if prev != u.Value {
				out[i].PrevValue = &prev
			}
			continue
		}
		out = append(out, u)
	}
	return out
}

func countAfter(current, upserts []storage.ProjectEntry) int {
	n := len(current)
	for _, u := range upserts {
		if findEntry(current, u.Section, u.Label) < 0 {
			n++
		}
	}
	return n
}

func refOr(ref, fallback string) string {
	if ref != "" {
		return ref
	}
	return fallback
}

func sourceWord(src storage.ProjectSource) string {
	switch src {
	case storage.SourceUser:
		return "the user's own value"
	case storage.SourceAgreed:
		return "an agreed decision"
	}
	return string(src)
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}

// UnmarshalJSON accepts project_id as 3, "3" or "Project:3": models copy the
// [Project:N] form from the project list as often as the bare number.
func (op *Operation) UnmarshalJSON(data []byte) error {
	type plain Operation
	aux := struct {
		*plain
		ProjectID json.RawMessage `json:"project_id"`
	}{plain: (*plain)(op)}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	op.ProjectID = 0
	raw := strings.TrimSpace(string(aux.ProjectID))
	if raw == "" || raw == "null" {
		return nil
	}
	var n int64
	if err := json.Unmarshal(aux.ProjectID, &n); err == nil {
		op.ProjectID = n
		return nil
	}
	var s string
	if err := json.Unmarshal(aux.ProjectID, &s); err != nil {
		return fmt.Errorf("project_id: %w", err)
	}
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, ":"); i >= 0 {
		s = s[i+1:]
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return fmt.Errorf("project_id %q is not a project number", s)
	}
	op.ProjectID = n
	return nil
}

// guardedSource reports whether an entry's provenance protects it: values the
// user gave or that were agreed change only with a reason.
func guardedSource(src storage.ProjectSource) bool {
	return src == storage.SourceUser || src == storage.SourceAgreed
}
