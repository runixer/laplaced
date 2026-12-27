package projects

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/runixer/laplaced/internal/storage"
)

// nearlyFullPercent is the share of a card limit from which the usage line
// asks the model to condense.
const nearlyFullPercent = 85

// sourceTag renders an entry's provenance as a short bracket tag. Tags stay
// English in every locale: the system prompt explains them, and a fixed
// vocabulary is easier for the model to respect than translated prose.
func sourceTag(e storage.ProjectEntry) string {
	switch e.Source {
	case storage.SourceUser:
		return "user"
	case storage.SourceExternal:
		return "source: " + e.SourceRef
	case storage.SourceComputed:
		return "computed"
	case storage.SourceAgreed:
		return "agreed"
	}
	return string(e.Source)
}

// IndexLine is the one-line listing of a project, shared by the context
// index, the list action and the reranker candidate pool.
func IndexLine(p storage.Project) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Project:%d] %s | %s", p.ID, p.Title, p.Status)
	if p.Summary != "" {
		b.WriteString(" | ")
		b.WriteString(p.Summary)
	}
	fmt.Fprintf(&b, " | updated %s", p.UpdatedAt.Format("2006-01-02"))
	return b.String()
}

// RenderCard renders a full card for the model.
//
//	<project id="3" title="Yellow jumper" status="active" updated="2026-12-14">
//	Summary: back done to the armholes
//	Next step: armhole cast-offs
//	## gauge
//	- own, after wash: 20 st x 30 rows / 10 cm [user]
//	- pattern: 18 x 29.5 [source: pattern "Silence"]
//	## decisions
//	- width: 58 cm [agreed] — ease +12 (was: 57 cm)
//	</project>
func RenderCard(c Card) string {
	p := c.Project
	var b strings.Builder
	fmt.Fprintf(&b, "<project id=\"%d\" title=\"%s\" status=\"%s\"", p.ID, attr(p.Title), p.Status)
	if !p.UpdatedAt.IsZero() {
		fmt.Fprintf(&b, " updated=\"%s\"", p.UpdatedAt.Format("2006-01-02"))
	}
	b.WriteString(">\n")
	if p.Summary != "" {
		fmt.Fprintf(&b, "Summary: %s\n", p.Summary)
	}
	if p.NextStep != "" {
		fmt.Fprintf(&b, "Next step: %s\n", p.NextStep)
	}
	// Group by section in first-appearance order, keeping entry order inside.
	var sections []string
	bySection := map[string][]storage.ProjectEntry{}
	for _, e := range c.Entries {
		k := normKey(e.Section)
		if _, ok := bySection[k]; !ok {
			sections = append(sections, k)
		}
		bySection[k] = append(bySection[k], e)
	}
	for _, k := range sections {
		entries := bySection[k]
		fmt.Fprintf(&b, "## %s\n", entries[0].Section)
		for _, e := range entries {
			fmt.Fprintf(&b, "- %s: %s [%s]", e.Label, e.Value, sourceTag(e))
			if e.Note != "" {
				fmt.Fprintf(&b, " — %s", e.Note)
			}
			if e.PrevValue != nil && *e.PrevValue != e.Value {
				fmt.Fprintf(&b, " (was: %s)", *e.PrevValue)
			}
			b.WriteByte('\n')
		}
	}
	b.WriteString("</project>")
	return b.String()
}

// cardChars is the size measured against the max_card_chars limit. The usage
// line is not part of it.
func cardChars(c Card) int {
	return utf8.RuneCountInString(RenderCard(c))
}

// usageLine tells the model how full a card is, so it condenses the card in
// the write that needs the room instead of learning the limit from a refusal.
func (s *Service) usageLine(c Card) string {
	chars, maxChars := cardChars(c), s.cfg.GetMaxCardChars()
	entries, maxEntries := len(c.Entries), s.cfg.GetMaxEntries()
	line := fmt.Sprintf("Project:%d card usage: %d of %d characters, %d of %d entries.",
		c.Project.ID, chars, maxChars, entries, maxEntries)
	if chars*100 >= maxChars*nearlyFullPercent || entries*100 >= maxEntries*nearlyFullPercent {
		line += " Nearly full: when adding entries, remove or merge outdated ones in the same call."
	}
	return line
}

func (s *Service) renderWithUsage(c Card) string {
	return RenderCard(c) + "\n" + s.usageLine(c)
}

// RenderContext renders the turn's project block: the index of open projects
// and the full cards selected for this turn. Empty when there is nothing open.
func (s *Service) RenderContext(open []storage.Project, cards []Card) string {
	if len(open) == 0 && len(cards) == 0 {
		return ""
	}
	inCard := map[int64]bool{}
	for _, c := range cards {
		inCard[c.Project.ID] = true
	}
	var b strings.Builder
	b.WriteString("<user_projects>\n")
	if len(open) > 0 {
		b.WriteString("Open projects (full card below only for the ones relevant now; manage_project get loads any other):\n")
		for _, p := range open {
			b.WriteString(IndexLine(p))
			if inCard[p.ID] {
				b.WriteString(" | card below")
			}
			b.WriteByte('\n')
		}
	}
	for _, c := range cards {
		b.WriteByte('\n')
		b.WriteString(s.renderWithUsage(c))
		b.WriteByte('\n')
	}
	b.WriteString("</user_projects>")
	return b.String()
}

func attr(s string) string {
	r := strings.NewReplacer("&", "&amp;", "\"", "&quot;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}
