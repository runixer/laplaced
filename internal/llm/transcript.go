package llm

import "strings"

// FlattenToolTranscript rewrites the tool-calling part of a conversation as
// plain dialogue, for a request that offers no tools.
//
// Withholding tools is not enough on its own: with tool calls and their
// results still in the history as native assistant.tool_calls / tool
// messages, Gemini (via OpenRouter) keeps acting as if the tool session were
// open. It calls a tool anyway, even with tool_choice "none" or no tool
// declarations at all, and the turn comes back with empty content. Replayed
// against real turns that failed this way, the flattened history
// produced a text answer every time.
//
// Each assistant message with tool calls becomes a plain assistant message:
// its own text (if any) followed by describeCalls(calls). Each tool result
// becomes a user message built by resultText from the originating call (zero
// value when the call ID is unknown) and the result content. Consecutive
// text-only user messages are merged, so several results of one round read
// as one message. Reasoning details of the rewritten assistant messages are
// dropped: they belong to the tool-call turns. Every other message is kept
// as is. The input slice is not modified.
func FlattenToolTranscript(
	messages []Message,
	describeCalls func(calls []ToolCall) string,
	resultText func(call ToolCall, content string) string,
) []Message {
	var round []ToolCall // calls of the latest assistant tool round
	next := 0            // position of the next result within that round
	flat := make([]Message, 0, len(messages))
	for _, m := range messages {
		switch {
		case m.Role == "assistant" && len(m.ToolCalls) > 0:
			round, next = m.ToolCalls, 0
			line := describeCalls(m.ToolCalls)
			if content := strings.TrimSpace(stringContent(m.Content)); content != "" {
				line = content + "\n" + line
			}
			flat = append(flat, Message{Role: "assistant", Content: line})
		case m.Role == "tool":
			text := resultText(matchToolCall(round, m.ToolCallID, next), stringContent(m.Content))
			next++
			if last := len(flat) - 1; last >= 0 && flat[last].Role == "user" {
				if prev, ok := flat[last].Content.(string); ok {
					flat[last].Content = prev + "\n\n" + text
					continue
				}
			}
			flat = append(flat, Message{Role: "user", Content: text})
		default:
			flat = append(flat, m)
		}
	}
	return flat
}

// matchToolCall finds the call a tool result answers: by ID when exactly one
// call in the round carries it, otherwise by position, since providers
// sometimes send empty or repeated IDs within a parallel batch.
func matchToolCall(round []ToolCall, id string, pos int) ToolCall {
	var match ToolCall
	n := 0
	for _, tc := range round {
		if tc.ID == id {
			match = tc
			n++
		}
	}
	if n == 1 {
		return match
	}
	if pos < len(round) {
		return round[pos]
	}
	return ToolCall{}
}

// stringContent returns a plain-string message content, or "" for any other
// content shape.
func stringContent(content any) string {
	s, _ := content.(string)
	return s
}
