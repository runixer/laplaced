package laplace

import (
	"sync"
	"testing"

	"github.com/runixer/laplaced/internal/agent/prompts"
	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/i18n"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildTools(t *testing.T) {
	translator, err := i18n.NewTranslator("en")
	require.NoError(t, err)

	tests := []struct {
		name     string
		cfg      *config.Config
		expected int
		verify   func(t *testing.T, tools []string)
	}{
		{
			name:     "no tools",
			cfg:      &config.Config{Tools: []config.ToolConfig{}},
			expected: 0,
		},
		{
			name: "single tool with config description",
			cfg: &config.Config{
				Tools: []config.ToolConfig{
					{
						Name:                 "search_web",
						Description:          "Search the web",
						ParameterDescription: "Query to search",
					},
				},
			},
			expected: 1,
			verify: func(t *testing.T, tools []string) {
				assert.Equal(t, []string{"search_web"}, tools)
			},
		},
		{
			name: "multiple tools",
			cfg: &config.Config{
				Tools: []config.ToolConfig{
					{Name: "search_web", Description: "Search web"},
					{Name: "search_history", Description: "Search history"},
					{Name: "manage_memory", Description: "Manage memory"},
				},
			},
			expected: 3,
			verify: func(t *testing.T, tools []string) {
				assert.ElementsMatch(t, []string{"search_web", "search_history", "manage_memory"}, tools)
			},
		},
		{
			name: "tool with default parameter description",
			cfg: &config.Config{
				Tools: []config.ToolConfig{
					{Name: "test_tool", Description: "A test tool"},
				},
			},
			expected: 1,
			verify: func(t *testing.T, tools []string) {
				// Should have the default parameter description
				assert.Equal(t, []string{"test_tool"}, tools)
			},
		},
		{
			name: "tool structure",
			cfg: &config.Config{
				Tools: []config.ToolConfig{
					{
						Name:                 "my_tool",
						Description:          "My description",
						ParameterDescription: "My param",
					},
				},
			},
			expected: 1,
			verify: func(t *testing.T, tools []string) {
				assert.Equal(t, []string{"my_tool"}, tools)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tools := BuildTools(tt.cfg, translator)
			assert.Len(t, tools, tt.expected)

			if tt.verify != nil {
				names := make([]string, len(tools))
				for i, tool := range tools {
					names[i] = tool.Function.Name
					// Verify basic structure
					assert.Equal(t, "function", tool.Type)
					assert.NotEmpty(t, tool.Function.Name)
					assert.NotEmpty(t, tool.Function.Description)
					assert.NotNil(t, tool.Function.Parameters)
				}
				tt.verify(t, names)
			}
		})
	}
}

func TestBuildTools_ParameterStructure(t *testing.T) {
	translator, err := i18n.NewTranslator("en")
	require.NoError(t, err)

	cfg := &config.Config{
		Tools: []config.ToolConfig{
			{Name: "test_tool", Description: "Test description"},
		},
	}

	tools := BuildTools(cfg, translator)
	require.Len(t, tools, 1)

	params, ok := tools[0].Function.Parameters.(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "object", params["type"])

	props, ok := params["properties"].(map[string]interface{})
	require.True(t, ok)
	queryParam, ok := props["query"].(map[string]interface{})
	require.True(t, ok)
	assert.Equal(t, "string", queryParam["type"])
	assert.NotEmpty(t, queryParam["description"])

	required, ok := params["required"].([]string)
	require.True(t, ok)
	assert.Equal(t, []string{"query"}, required)
}

func TestBuildTools_ImageGenerationDescriptionKeepsMediaLayoutRichOnly(t *testing.T) {
	translator, err := i18n.NewTranslator("en")
	require.NoError(t, err)

	for _, lang := range []string{"en", "ru"} {
		t.Run(lang, func(t *testing.T) {
			cfg := &config.Config{
				Bot:   config.BotConfig{Language: lang},
				Tools: []config.ToolConfig{{Name: "generate_image"}},
			}
			tools := BuildTools(cfg, translator)
			require.Len(t, tools, 1)
			description := tools[0].Function.Description
			assert.Contains(t, description, "input_artifact_ids")
			assert.NotContains(t, description, "MEDIA:n",
				"the static tool schema is shared with legacy/Mattermost turns")
			assert.NotContains(t, description, "###MEDIA:")
			assert.NotContains(t, description, "1000")
		})
	}
}

// TestImageGenerationSchemaEnums guards the generate_image schema against
// silently advertising values the upstream model rejects. The schema is now
// derived from ImageGeneratorConfig.SupportedImageSizes / SupportedAspectRatios,
// so the test verifies the wiring across two real-world fixtures (nano banana
// and openai/gpt-5.4-image-2) plus the empty-list fallback.
//
// When the upstream enum doesn't match what the LLM advertised, callers see a
// 400 INVALID_ARGUMENT and the bot makes up a "safety filter" story to the user
// — the regressions that motivated this guard. Both enum sets were verified
// end-to-end via curl on 2026-04-30.
func TestImageGenerationSchemaEnums(t *testing.T) {
	geminiSizes := []string{"1K", "2K", "4K"}
	geminiAspects := []string{
		"1:1", "2:3", "3:2", "3:4", "4:3", "4:5", "5:4",
		"9:16", "16:9", "21:9",
		"1:4", "4:1", "1:8", "8:1",
	}
	openaiSizes := []string{"1K", "2K"}
	openaiAspects := []string{
		"1:1", "2:3", "3:2", "3:4", "4:3", "4:5", "5:4",
		"9:16", "16:9", "21:9",
	}

	tests := []struct {
		name        string
		cfg         *config.ImageGeneratorConfig
		wantSizes   []string
		wantAspects []string
		// forbidden values that MUST NOT appear in the schema for this fixture.
		forbiddenSizes   []string
		forbiddenAspects []string
	}{
		{
			name: "nano banana — full set",
			cfg: &config.ImageGeneratorConfig{
				SupportedImageSizes:   geminiSizes,
				SupportedAspectRatios: geminiAspects,
			},
			wantSizes:        geminiSizes,
			wantAspects:      geminiAspects,
			forbiddenSizes:   []string{"0.5K", "512"},
			forbiddenAspects: nil,
		},
		{
			name: "openai/gpt-5.4-image-2 — narrowed set",
			cfg: &config.ImageGeneratorConfig{
				SupportedImageSizes:   openaiSizes,
				SupportedAspectRatios: openaiAspects,
			},
			wantSizes:        openaiSizes,
			wantAspects:      openaiAspects,
			forbiddenSizes:   []string{"4K", "0.5K"},
			forbiddenAspects: []string{"1:4", "4:1", "1:8", "8:1"},
		},
		{
			name:             "empty config — falls back to gemini superset",
			cfg:              &config.ImageGeneratorConfig{},
			wantSizes:        geminiSizes,
			wantAspects:      geminiAspects,
			forbiddenSizes:   []string{"0.5K", "512"},
			forbiddenAspects: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			schema := buildImageGenerationSchema(tt.cfg)
			props, ok := schema["properties"].(map[string]interface{})
			require.True(t, ok)

			imageSize, ok := props["image_size"].(map[string]interface{})
			require.True(t, ok, "image_size property missing from schema")
			gotSizes, ok := imageSize["enum"].([]string)
			require.True(t, ok)
			assert.Equal(t, tt.wantSizes, gotSizes)
			for _, v := range tt.forbiddenSizes {
				assert.NotContains(t, gotSizes, v,
					"image_size enum must not include %q for this model", v)
			}

			aspectRatio, ok := props["aspect_ratio"].(map[string]interface{})
			require.True(t, ok, "aspect_ratio property missing from schema")
			gotAspects, ok := aspectRatio["enum"].([]string)
			require.True(t, ok)
			assert.Equal(t, tt.wantAspects, gotAspects)
			for _, v := range tt.forbiddenAspects {
				assert.NotContains(t, gotAspects, v,
					"aspect_ratio enum must not include %q for this model", v)
			}
		})
	}
}

func TestImageGenerationSchemaRequiresDeliveryMode(t *testing.T) {
	schema := buildImageGenerationSchema(&config.ImageGeneratorConfig{})
	props := schema["properties"].(map[string]interface{})
	delivery := props["delivery_mode"].(map[string]interface{})
	assert.Equal(t, "string", delivery["type"])
	assert.Equal(t, []string{"preview", "original", "preview_and_original"}, delivery["enum"])
	assert.Equal(t, []string{"prompt", "delivery_mode"}, schema["required"])
}

func TestToolsForRequest_SendArtifactsIsPrivateRichOnly(t *testing.T) {
	translator, err := i18n.NewTranslator("en")
	require.NoError(t, err)
	cfg := &config.Config{
		Bot: config.BotConfig{Language: "en"},
		Tools: []config.ToolConfig{
			{Name: "generate_image"},
			// Even an accidental config entry must not put this capability in
			// the process-wide base slice.
			{Name: "send_artifacts"},
		},
	}
	agent := &Laplace{cfg: cfg, translator: translator, tools: BuildTools(cfg, translator)}

	require.Len(t, agent.tools, 1)
	assert.Equal(t, "generate_image", agent.tools[0].Function.Name)

	legacy := agent.toolsForRequest(false)
	require.Len(t, legacy, 1)
	assert.Equal(t, "generate_image", legacy[0].Function.Name)
	legacyParams := legacy[0].Function.Parameters.(map[string]interface{})
	legacyDelivery := legacyParams["properties"].(map[string]interface{})["delivery_mode"].(map[string]interface{})
	assert.Equal(t, []string{"preview"}, legacyDelivery["enum"])

	rich := agent.toolsForRequest(true)
	require.Len(t, rich, 2)
	assert.Equal(t, "generate_image", rich[0].Function.Name)
	richParams := rich[0].Function.Parameters.(map[string]interface{})
	richDelivery := richParams["properties"].(map[string]interface{})["delivery_mode"].(map[string]interface{})
	assert.Equal(t, []string{"preview", "original", "preview_and_original"}, richDelivery["enum"])
	tool := rich[1]
	assert.Equal(t, "send_artifacts", tool.Function.Name)
	params := tool.Function.Parameters.(map[string]interface{})
	assert.Equal(t, []string{"items"}, params["required"])
	items := params["properties"].(map[string]interface{})["items"].(map[string]interface{})
	assert.Equal(t, 1, items["minItems"])
	assert.Equal(t, 10, items["maxItems"])
	item := items["items"].(map[string]interface{})
	assert.Equal(t, []string{"artifact_id", "mode"}, item["required"])
	mode := item["properties"].(map[string]interface{})["mode"].(map[string]interface{})
	assert.Equal(t, []string{"auto", "preview", "original", "preview_and_original"}, mode["enum"])
}

func TestToolsForRequest_DoesNotMutateSharedSlice(t *testing.T) {
	translator, err := i18n.NewTranslator("en")
	require.NoError(t, err)
	cfg := &config.Config{
		Bot:   config.BotConfig{Language: "en"},
		Tools: []config.ToolConfig{{Name: "generate_image"}},
	}
	agent := &Laplace{cfg: cfg, translator: translator, tools: BuildTools(cfg, translator)}

	const workers = 64
	var wg sync.WaitGroup
	lengths := make(chan int, workers)
	for i := 0; i < workers; i++ {
		rich := i%2 == 0
		wg.Add(1)
		go func() {
			defer wg.Done()
			requestTools := agent.toolsForRequest(rich)
			lengths <- len(requestTools)
			// A caller changing its request-local slice must not touch l.tools
			// or another concurrent request's slice.
			requestTools[0].Function.Name = "request-local-mutation"
		}()
	}
	wg.Wait()
	close(lengths)

	var one, two int
	for length := range lengths {
		switch length {
		case 1:
			one++
		case 2:
			two++
		}
	}
	assert.Equal(t, workers/2, one)
	assert.Equal(t, workers/2, two)
	assert.Equal(t, "generate_image", agent.tools[0].Function.Name)
	assert.Len(t, agent.tools, 1)
}

func TestBuildTools_ReadURLSchema(t *testing.T) {
	translator, err := i18n.NewTranslator("en")
	require.NoError(t, err)

	cfg := &config.Config{Tools: []config.ToolConfig{{Name: "read_url"}}}
	tools := BuildTools(cfg, translator)
	require.Len(t, tools, 1)

	params, ok := tools[0].Function.Parameters.(map[string]interface{})
	require.True(t, ok, "parameters is not a schema map")
	props, ok := params["properties"].(map[string]interface{})
	require.True(t, ok, "properties missing from schema")

	// read_url takes a URL, not the default query parameter.
	urlProp, ok := props["url"].(map[string]interface{})
	require.True(t, ok, "url property missing from read_url schema")
	assert.NotEmpty(t, urlProp["description"])
	assert.NotContains(t, props, "query")
	assert.Equal(t, []string{"url"}, params["required"])
}

func TestBuildTools_WatchVideoSchema(t *testing.T) {
	for _, lang := range []string{"en", "ru"} {
		t.Run(lang, func(t *testing.T) {
			translator, err := i18n.NewTranslator(lang)
			require.NoError(t, err)

			cfg := &config.Config{Bot: config.BotConfig{Language: lang}, Tools: []config.ToolConfig{{Name: "watch_video"}}}
			tools := BuildTools(cfg, translator)
			require.Len(t, tools, 1)
			assert.Equal(t, "watch_video", tools[0].Function.Name)
			assert.NotEqual(t, "tools.watch_video.description", tools[0].Function.Description, "description must be localized")
			assert.Contains(t, tools[0].Function.Description, "rewatch")

			params, ok := tools[0].Function.Parameters.(map[string]interface{})
			require.True(t, ok)
			props, ok := params["properties"].(map[string]interface{})
			require.True(t, ok)
			assert.Equal(t, []string{"url"}, params["required"])
			for name, typ := range map[string]string{"url": "string", "question": "string", "rewatch": "boolean"} {
				prop, ok := props[name].(map[string]interface{})
				require.True(t, ok, "%s property missing", name)
				assert.Equal(t, typ, prop["type"], name)
				desc, _ := prop["description"].(string)
				assert.NotEmpty(t, desc, name)
				assert.NotContains(t, desc, "tools.watch_video.", "%s description must be localized", name)
			}
			assert.NotContains(t, props, "query")
		})
	}
}

// TestSystemPrompt_WatchSectionTracksTool checks the WATCH protocol section
// appears only when watch_video is exposed, in both languages.
func TestSystemPrompt_WatchSectionTracksTool(t *testing.T) {
	for _, lang := range []string{"en", "ru"} {
		t.Run(lang, func(t *testing.T) {
			translator, err := i18n.NewTranslator(lang)
			require.NoError(t, err)
			render := func(watch bool) string {
				t.Helper()
				p, err := translator.GetTemplate(lang, "bot.system_prompt", prompts.LaplaceParams{
					Date: "2026-12-14", BotName: "Bot", ReadURL: true, WatchVideo: watch,
				})
				require.NoError(t, err)
				return p
			}
			assert.Contains(t, render(true), "(watch_video):")
			assert.NotContains(t, render(false), "watch_video")
		})
	}
}

func TestBuildTools_CalculateSchema(t *testing.T) {
	for _, lang := range []string{"en", "ru"} {
		t.Run(lang, func(t *testing.T) {
			translator, err := i18n.NewTranslator(lang)
			require.NoError(t, err)

			cfg := &config.Config{Bot: config.BotConfig{Language: lang}, Tools: []config.ToolConfig{{Name: "calculate"}}}
			tools := BuildTools(cfg, translator)
			require.Len(t, tools, 1)
			assert.Equal(t, "calculate", tools[0].Function.Name)
			assert.Contains(t, tools[0].Function.Description, "Starlark")
			assert.Contains(t, tools[0].Function.Description, "pow(x, y)")

			params, ok := tools[0].Function.Parameters.(map[string]interface{})
			require.True(t, ok)
			props, ok := params["properties"].(map[string]interface{})
			require.True(t, ok)
			assert.Equal(t, []string{"code"}, params["required"])
			code, ok := props["code"].(map[string]interface{})
			require.True(t, ok, "code property missing")
			assert.Equal(t, "string", code["type"])
			desc, _ := code["description"].(string)
			assert.NotEmpty(t, desc)
			assert.NotContains(t, desc, "tools.calculate.")
			assert.NotContains(t, props, "query")
		})
	}
}

// TestSystemPrompt_CalcSectionTracksTool checks the CALCULATIONS protocol
// section appears only when calculate is exposed, in both languages.
func TestSystemPrompt_CalcSectionTracksTool(t *testing.T) {
	for _, lang := range []string{"en", "ru"} {
		t.Run(lang, func(t *testing.T) {
			translator, err := i18n.NewTranslator(lang)
			require.NoError(t, err)
			render := func(calc bool) string {
				t.Helper()
				p, err := translator.GetTemplate(lang, "bot.system_prompt", prompts.LaplaceParams{
					Date: "2026-12-15", BotName: "Bot", Calculate: calc,
				})
				require.NoError(t, err)
				return p
			}
			assert.Contains(t, render(true), "(calculate):")
			assert.NotContains(t, render(false), "calculate")
		})
	}
}
