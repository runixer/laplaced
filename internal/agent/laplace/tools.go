package laplace

import (
	"fmt"
	"strings"

	"github.com/runixer/laplaced/internal/config"
	"github.com/runixer/laplaced/internal/i18n"
	"github.com/runixer/laplaced/internal/llm"
)

// BuildTools creates LLM tool definitions from config.
func BuildTools(cfg *config.Config, translator *i18n.Translator) []llm.Tool {
	var tools []llm.Tool
	lang := cfg.Bot.Language

	for _, toolCfg := range cfg.Tools {
		// send_artifacts is capability-scoped per request. Keeping it out of the
		// shared base slice makes it impossible to leak into legacy/group turns.
		if toolCfg.Name == "send_artifacts" {
			continue
		}
		desc := toolCfg.Description
		if desc == "" {
			desc = translator.Get(lang, "tools."+toolCfg.Name+".description")
		}

		var parameters map[string]interface{}
		switch toolCfg.Name {
		case "generate_image":
			parameters = buildImageGenerationSchema(&cfg.Agents.ImageGenerator)
		case "generate_video":
			parameters = buildVideoGenerationSchema(&cfg.Agents.VideoGenerator)
		case "privacy_mode":
			// privacy_mode takes an enable/disable action, not a query.
			paramDesc := toolCfg.ParameterDescription
			if paramDesc == "" {
				paramDesc = translator.Get(lang, "tools.privacy_mode.parameter_description")
			}
			if paramDesc == "" {
				paramDesc = "Action: 'enable' to exclude new messages from long-term memory, 'disable' to store normally again."
			}
			parameters = map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"action": map[string]interface{}{
						"type":        "string",
						"enum":        []string{"enable", "disable"},
						"description": paramDesc,
					},
				},
				"required": []string{"action"},
			}
		case "read_url":
			// read_url takes a URL, not a search query — its own parameter
			// name keeps the model from pasting queries into it.
			paramDesc := toolCfg.ParameterDescription
			if paramDesc == "" {
				paramDesc = translator.Get(lang, "tools.read_url.parameter_description")
			}
			if paramDesc == "" {
				paramDesc = "Full URL of the page to read (https://...)."
			}
			parameters = map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"url": map[string]interface{}{
						"type":        "string",
						"description": paramDesc,
					},
				},
				"required": []string{"url"},
			}
		case "calculate":
			paramDesc := toolCfg.ParameterDescription
			if paramDesc == "" {
				paramDesc = translator.Get(lang, "tools.calculate.parameter_description")
			}
			if paramDesc == "" {
				paramDesc = "Starlark program."
			}
			parameters = map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"code": map[string]interface{}{
						"type":        "string",
						"description": paramDesc,
					},
				},
				"required": []string{"code"},
			}
		case "watch_video":
			parameters = buildWatchVideoSchema(lang, translator, toolCfg.ParameterDescription)
		case "manage_project":
			parameters = buildManageProjectSchema(lang, translator)
		default:
			paramDesc := toolCfg.ParameterDescription
			if paramDesc == "" {
				paramDesc = translator.Get(lang, "tools."+toolCfg.Name+".parameter_description")
			}
			if paramDesc == "" {
				paramDesc = "Input prompt for the tool"
			}
			parameters = map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"query": map[string]interface{}{
						"type":        "string",
						"description": paramDesc,
					},
				},
				"required": []string{"query"},
			}
		}

		tool := llm.Tool{
			Type: "function",
			Function: llm.ToolFunction{
				Name:        toolCfg.Name,
				Description: desc,
				Parameters:  parameters,
			},
		}
		tools = append(tools, tool)
	}

	return tools
}

// toolsForRequest returns a fresh tool slice for one Execute call. The shared
// base slice is immutable: send_artifacts is appended only for turns that the
// caller has already classified as private Telegram rich output.
func (l *Laplace) toolsForRequest(richOutput bool) []llm.Tool {
	extra := 0
	if richOutput {
		extra = 1
	}
	tools := make([]llm.Tool, 0, len(l.tools)+extra)
	for _, tool := range l.tools {
		// Defense in depth for tests/embedders constructing Laplace manually.
		if tool.Function.Name == "send_artifacts" {
			continue
		}
		if !richOutput && tool.Function.Name == "generate_image" {
			tool = previewOnlyImageTool(tool)
		}
		tools = append(tools, tool)
	}
	if richOutput {
		lang := "en"
		if l.cfg != nil && l.cfg.Bot.Language != "" {
			lang = l.cfg.Bot.Language
		}
		tools = append(tools, buildSendArtifactsTool(lang, l.translator))
	}
	return tools
}

// previewOnlyImageTool keeps the private-only artifact policy structural. A
// group, shadow, legacy or non-Telegram turn may still generate images through
// the existing compatibility path, but cannot ask the model for a Document
// presentation that the caller is not allowed to deliver.
func previewOnlyImageTool(tool llm.Tool) llm.Tool {
	parameters, _ := cloneToolSchemaValue(tool.Function.Parameters).(map[string]interface{})
	properties, _ := parameters["properties"].(map[string]interface{})
	delivery, _ := properties["delivery_mode"].(map[string]interface{})
	if delivery != nil {
		delivery["enum"] = []string{"preview"}
		delivery["description"] = "Use preview. Original-file delivery is available only in an eligible private rich chat."
	}
	tool.Function.Parameters = parameters
	return tool
}

func cloneToolSchemaValue(value interface{}) interface{} {
	switch typed := value.(type) {
	case map[string]interface{}:
		clone := make(map[string]interface{}, len(typed))
		for key, child := range typed {
			clone[key] = cloneToolSchemaValue(child)
		}
		return clone
	case []string:
		return append([]string(nil), typed...)
	case []interface{}:
		clone := make([]interface{}, len(typed))
		for i, child := range typed {
			clone[i] = cloneToolSchemaValue(child)
		}
		return clone
	default:
		return value
	}
}

// buildImageGenerationSchema returns the JSON schema for the generate_image
// tool, with the aspect_ratio and image_size enums derived from
// ImageGeneratorConfig so the LLM only ever sees options the upstream model
// accepts. Empty lists fall back to the nano-banana superset for safety.
func buildImageGenerationSchema(cfg *config.ImageGeneratorConfig) map[string]interface{} {
	sizes := cfg.SupportedImageSizes
	if len(sizes) == 0 {
		sizes = []string{"1K", "2K", "4K"}
	}
	aspects := cfg.SupportedAspectRatios
	if len(aspects) == 0 {
		aspects = []string{
			"1:1", "2:3", "3:2", "3:4", "4:3", "4:5", "5:4",
			"9:16", "16:9", "21:9",
			"1:4", "4:1", "1:8", "8:1",
		}
	}
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"prompt": map[string]interface{}{
				"type":        "string",
				"description": "Detailed image description in any language. Be specific about subject, style, composition, lighting.",
			},
			"aspect_ratio": map[string]interface{}{
				"type":        "string",
				"enum":        aspects,
				"description": "Aspect ratio. Default is 9:16 (vertical, optimized for phone screens) — leave unset for portraits, selfies, and most everyday shots. Override only when the framing actively wants something else: 16:9 for wide/landscape, 1:1 for square, 21:9 for cinematic.",
			},
			"image_size": map[string]interface{}{
				"type":        "string",
				"enum":        sizes,
				"description": "Output resolution. Default 1K. Higher sizes cost more and take longer.",
			},
			"input_artifact_ids": map[string]interface{}{
				"type":        "array",
				"items":       map[string]interface{}{"type": "integer"},
				"description": "Optional artifact IDs from <artifact_context> or history to use as reference/edit source. When omitted, any photos attached to the current user message are used automatically.",
			},
			"delivery_mode": map[string]interface{}{
				"type":        "string",
				"enum":        []string{"preview", "original", "preview_and_original"},
				"description": "How to deliver this generated image. Use preview by default. Use original only when the user explicitly asks for a file/original/no compression, and preview_and_original only when they explicitly ask for both.",
			},
		},
		"required": []string{"prompt", "delivery_mode"},
	}
}

// buildVideoGenerationSchema returns the generate_video JSON schema; the
// aspect_ratio and duration enums come from VideoGeneratorConfig so the model
// only sees values the configured upstream model accepts.
func buildVideoGenerationSchema(cfg *config.VideoGeneratorConfig) map[string]interface{} {
	schema := map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"prompt": map[string]interface{}{
				"type": "string",
				"description": "Detailed shot description in any language: subject, action, camera movement, style, lighting. " +
					"Put any spoken lines in quotes in the language they should be spoken. " +
					"Do not ask for phone frames, app UI, Reels/Stories overlays or captions — describe only the scene itself.",
			},
			"aspect_ratio": map[string]interface{}{
				"type":        "string",
				"enum":        cfg.SupportedAspectRatios,
				"description": fmt.Sprintf("Frame shape. Default %s. An input photo is center-cropped to it, so match the photo's orientation.", cfg.DefaultAspectRatio),
			},
			"duration": map[string]interface{}{
				"type":        "integer",
				"enum":        cfg.SupportedDurations,
				"description": fmt.Sprintf("Clip length in seconds. Default %d. Cost grows with length.", cfg.DefaultDuration),
			},
			"audio": map[string]interface{}{
				"type":        "boolean",
				"description": "Generate a soundtrack (speech, ambience, music). Default true; set false only when the user wants a silent clip.",
			},
			"input_artifact_ids": map[string]interface{}{
				"type":        "array",
				"items":       map[string]interface{}{"type": "integer"},
				"description": "Optional image artifact IDs from <artifact_context> or history: the first becomes the first frame, a second one the last frame. When omitted, photos attached to the current user message are used automatically.",
			},
		},
		"required": []string{"prompt"},
	}
	if cfg.AudioAlwaysOn {
		// The model cannot make a silent clip, so don't offer one: the chat
		// model would otherwise promise silence and deliver a soundtrack.
		props := schema["properties"].(map[string]interface{})
		delete(props, "audio")
		prompt := props["prompt"].(map[string]interface{})
		prompt["description"] = prompt["description"].(string) +
			" Every clip comes with a soundtrack; a silent clip is not possible, so tell the user if they ask for one."
	}
	return schema
}

// buildSendArtifactsTool returns the private-rich-only declarative artifact
// delivery tool. The handler stages a delivery plan; the model never receives
// filesystem paths or transport identifiers.
func buildSendArtifactsTool(lang string, translator *i18n.Translator) llm.Tool {
	description := ""
	if translator != nil {
		description = translator.Get(lang, "tools.send_artifacts.description")
	}
	if description == "" {
		description = "Send existing trusted artifacts to the user in the requested presentation. Use only artifact IDs supplied by the application in the current turn."
	}
	return llm.Tool{
		Type: "function",
		Function: llm.ToolFunction{
			Name:        "send_artifacts",
			Description: description,
			Parameters: map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"items": map[string]interface{}{
						"type":        "array",
						"minItems":    1,
						"maxItems":    10,
						"description": "Artifacts to deliver, in the exact requested order.",
						"items": map[string]interface{}{
							"type":                 "object",
							"additionalProperties": false,
							"properties": map[string]interface{}{
								"artifact_id": map[string]interface{}{
									"type":        "integer",
									"description": "An exact ID from the trusted artifact inventory supplied in this turn. Never guess an ID.",
								},
								"mode": map[string]interface{}{
									"type":        "string",
									"enum":        []string{"auto", "preview", "original", "preview_and_original"},
									"description": "auto chooses preview for a compatible image and original for other files; preview/original select one presentation; preview_and_original requests both.",
								},
							},
							"required": []string{"artifact_id", "mode"},
						},
					},
				},
				"required":             []string{"items"},
				"additionalProperties": false,
			},
		},
	}
}

// buildWatchVideoSchema is the watch_video argument schema: the video URL,
// an optional question to answer, and rewatch to bypass saved notes.
func buildWatchVideoSchema(lang string, translator *i18n.Translator, urlDesc string) map[string]interface{} {
	get := func(key, fallback string) string {
		if translator != nil {
			if v := translator.Get(lang, key); v != "" && v != key {
				return v
			}
		}
		return fallback
	}
	if urlDesc == "" {
		urlDesc = get("tools.watch_video.parameter_description", "YouTube video URL as the user sent it (watch, youtu.be, shorts).")
	}
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"url": map[string]interface{}{
				"type":        "string",
				"description": urlDesc,
			},
			"question": map[string]interface{}{
				"type":        "string",
				"description": get("tools.watch_video.question_description", "What the user wants to know from the video. Omit for full notes."),
			},
			"rewatch": map[string]interface{}{
				"type":        "boolean",
				"description": get("tools.watch_video.rewatch_description", "Watch again even if saved notes exist. Use only when saved notes lack what the user asks."),
			},
		},
		"required": []string{"url"},
	}
}

// buildManageProjectSchema is the manage_project argument schema: one action
// per call, header fields, and entry sets/removals with provenance.
func buildManageProjectSchema(lang string, translator *i18n.Translator) map[string]interface{} {
	get := func(key, fallback string) string {
		if translator != nil {
			if v := translator.Get(lang, "tools.manage_project."+key); v != "" && v != "tools.manage_project."+key {
				return v
			}
		}
		return fallback
	}
	str := func(desc string) map[string]interface{} {
		return map[string]interface{}{"type": "string", "description": desc}
	}
	return map[string]interface{}{
		"type": "object",
		"properties": map[string]interface{}{
			"action": map[string]interface{}{
				"type":        "string",
				"enum":        []string{"create", "update", "get", "list"},
				"description": get("action_description", "create a card, update one, get a full card, or list all projects including completed ones."),
			},
			"project_id": map[string]interface{}{
				"type":        "integer",
				"description": get("project_id_description", "Project number N from [Project:N]. Required for update and get."),
			},
			"title":     str(get("title_description", "Short name the user would recognize (garment + yarn, room, course). Required for create.")),
			"summary":   str(get("summary_description", "One line: what it is and where it stands now.")),
			"next_step": str(get("next_step_description", "The next concrete step, or what is still open.")),
			"status": map[string]interface{}{
				"type":        "string",
				"enum":        []string{"active", "paused", "completed", "archived"},
				"description": get("status_description", "Lifecycle: active (being worked on), paused (on hold or an idea for later), completed, archived."),
			},
			"set": map[string]interface{}{
				"type":        "array",
				"description": get("set_description", "Entries to add or change. An existing (section, label) is replaced."),
				"items": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"section": str(get("section_description", "Group, e.g. materials, gauge, measurements, decisions, plan, progress, rejected.")),
						"label":   str(get("label_description", "What the value is, specific enough to tell similar values apart (e.g. 'gauge after wash').")),
						"value":   str(get("value_description", "The value with units, exactly as established.")),
						"source": map[string]interface{}{
							"type":        "string",
							"enum":        []string{"user", "source", "computed", "agreed"},
							"description": get("source_description", "user = the user's own measurement/choice/report; source = from a pattern, video, site or author (name it in source_ref); computed = calculated (inputs in note); agreed = decided together in this conversation."),
						},
						"source_ref": str(get("source_ref_description", "For source: which pattern, video, site or author.")),
						"note":       str(get("note_description", "Short qualifier: conditions, formula inputs, 'not final yet'.")),
					},
					"required": []string{"section", "label", "value", "source"},
				},
			},
			"remove": map[string]interface{}{
				"type":        "array",
				"description": get("remove_description", "Entries to delete (outdated or wrong)."),
				"items": map[string]interface{}{
					"type": "object",
					"properties": map[string]interface{}{
						"section": map[string]interface{}{"type": "string"},
						"label":   map[string]interface{}{"type": "string"},
					},
					"required": []string{"section", "label"},
				},
			},
			"reason": str(get("reason_description", "Why this change: required when replacing a user or agreed value (re-measured, re-decided).")),
		},
		"required": []string{"action"},
	}
}

// flattenToolRounds rewrites the tool rounds of the conversation as plain
// dialogue for the synthesis turn, which offers no tools (see
// llm.FlattenToolTranscript for why native tool history is not enough).
func (l *Laplace) flattenToolRounds(messages []llm.Message) []llm.Message {
	lang := l.cfg.Bot.Language
	return llm.FlattenToolTranscript(messages,
		func(calls []llm.ToolCall) string {
			parts := make([]string, len(calls))
			for i, tc := range calls {
				parts[i] = tc.Function.Name + "(" + tc.Function.Arguments + ")"
			}
			return l.translator.Get(lang, "bot.tool_transcript_calls", strings.Join(parts, "; "))
		},
		func(tc llm.ToolCall, content string) string {
			return l.translator.Get(lang, "bot.tool_transcript_result", tc.Function.Name) + "\n\n" + content
		},
	)
}
