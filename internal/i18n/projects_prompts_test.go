package i18n

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/runixer/laplaced/internal/agent/prompts"
)

// The project sections of the real prompts must render only when the flags
// are on, and leave no trace (not even whitespace) when they are off.
func TestPrompts_ProjectSectionsGated(t *testing.T) {
	tr, err := NewTranslator("en")
	require.NoError(t, err)

	type pair struct{ off, on any }
	cases := map[string]pair{
		"rag.reranker_system_prompt": {
			off: prompts.RerankerParams{Profile: "P", RecentTopics: "R", MaxTopics: 5},
			on:  prompts.RerankerParams{Profile: "P", RecentTopics: "R", MaxTopics: 5, HasProjects: true, MaxProjects: 2},
		},
		"rag.reranker_user_prompt": {
			off: prompts.RerankerUserParams{Query: "Q", Candidates: "C"},
			on:  prompts.RerankerUserParams{Query: "Q", Candidates: "C", ProjectCandidates: "[Project:1] Shed"},
		},
		"bot.system_prompt": {
			off: prompts.LaplaceParams{BotName: "B"},
			on:  prompts.LaplaceParams{BotName: "B", Projects: true},
		},
	}
	for _, lang := range []string{"en", "ru"} {
		for key, c := range cases {
			off, err := tr.GetTemplate(lang, key, c.off)
			require.NoError(t, err, "%s %s", lang, key)
			on, err := tr.GetTemplate(lang, key, c.on)
			require.NoError(t, err, "%s %s", lang, key)

			for _, marker := range projectMarkers {
				assert.NotContains(t, off, marker, "%s %s: project text leaks with the flag off", lang, key)
			}
			assert.True(t, containsAny(on, projectMarkers), "%s %s: flag on renders no project section", lang, key)
			assert.Greater(t, len(on), len(off), "%s %s", lang, key)
		}
	}
}

// projectMarkers are strings that only the gated project sections contain.
var projectMarkers = []string{"<projects>", "project_candidates", "project_ids", "Project:", "manage_project", "<user_projects>"}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
