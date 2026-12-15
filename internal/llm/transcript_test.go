package llm

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFlattenToolTranscript(t *testing.T) {
	call := func(id, name, args string) ToolCall {
		tc := ToolCall{ID: id, Type: "function"}
		tc.Function.Name, tc.Function.Arguments = name, args
		return tc
	}
	describe := func(calls []ToolCall) string {
		parts := make([]string, len(calls))
		for i, c := range calls {
			parts[i] = c.Function.Name + "(" + c.Function.Arguments + ")"
		}
		return "Called: " + strings.Join(parts, "; ")
	}
	result := func(c ToolCall, content string) string {
		name := c.Function.Name
		if name == "" {
			name = "?"
		}
		return "Result of " + name + ":\n" + content
	}
	media := []any{TextPart{Type: "text", Text: "question"}}

	tests := []struct {
		name  string
		input []Message
		want  []Message
	}{
		{
			name:  "no tool rounds stays unchanged",
			input: []Message{{Role: "system", Content: "sys"}, {Role: "user", Content: media}},
			want:  []Message{{Role: "system", Content: "sys"}, {Role: "user", Content: media}},
		},
		{
			name: "rounds become plain dialogue, reasoning dropped, trailing system kept",
			input: []Message{
				{Role: "system", Content: "sys"},
				{Role: "user", Content: media},
				{Role: "assistant", ToolCalls: []ToolCall{call("a", "search_history", `{"query":"x"}`)}, ReasoningDetails: "sig"},
				{Role: "tool", ToolCallID: "a", Content: "nothing found"},
				{Role: "assistant", Content: "  Trying the web.  ", ToolCalls: []ToolCall{call("b", "internet_search", `{"query":"y"}`)}},
				{Role: "tool", ToolCallID: "b", Content: "web answer"},
				{Role: "system", Content: "answer now"},
			},
			want: []Message{
				{Role: "system", Content: "sys"},
				{Role: "user", Content: media},
				{Role: "assistant", Content: `Called: search_history({"query":"x"})`},
				{Role: "user", Content: "Result of search_history:\nnothing found"},
				{Role: "assistant", Content: "Trying the web.\n" + `Called: internet_search({"query":"y"})`},
				{Role: "user", Content: "Result of internet_search:\nweb answer"},
				{Role: "system", Content: "answer now"},
			},
		},
		{
			name: "parallel results merge, unknown call id still rendered",
			input: []Message{
				{Role: "assistant", ToolCalls: []ToolCall{call("a", "search_history", "{}"), call("b", "search_people", "{}")}},
				{Role: "tool", ToolCallID: "a", Content: "r1"},
				{Role: "tool", ToolCallID: "b", Content: "r2"},
				{Role: "tool", ToolCallID: "zzz", Content: "r3"},
			},
			want: []Message{
				{Role: "assistant", Content: "Called: search_history({}); search_people({})"},
				{Role: "user", Content: "Result of search_history:\nr1\n\nResult of search_people:\nr2\n\nResult of ?:\nr3"},
			},
		},
		{
			name: "empty or repeated ids fall back to call order",
			input: []Message{
				{Role: "assistant", ToolCalls: []ToolCall{call("", "search_history", "{}"), call("", "search_people", "{}")}},
				{Role: "tool", ToolCallID: "", Content: "r1"},
				{Role: "tool", ToolCallID: "", Content: "r2"},
				{Role: "assistant", ToolCalls: []ToolCall{call("x", "internet_search", "{}"), call("x", "read_url", "{}")}},
				{Role: "tool", ToolCallID: "x", Content: "r3"},
				{Role: "tool", ToolCallID: "x", Content: "r4"},
			},
			want: []Message{
				{Role: "assistant", Content: "Called: search_history({}); search_people({})"},
				{Role: "user", Content: "Result of search_history:\nr1\n\nResult of search_people:\nr2"},
				{Role: "assistant", Content: "Called: internet_search({}); read_url({})"},
				{Role: "user", Content: "Result of internet_search:\nr3\n\nResult of read_url:\nr4"},
			},
		},
		{
			name: "result after a multimodal user message is not merged into it",
			input: []Message{
				{Role: "assistant", ToolCalls: []ToolCall{call("a", "generate_image", "{}")}},
				{Role: "user", Content: media},
				{Role: "tool", ToolCallID: "a", Content: "done"},
			},
			want: []Message{
				{Role: "assistant", Content: "Called: generate_image({})"},
				{Role: "user", Content: media},
				{Role: "user", Content: "Result of generate_image:\ndone"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			before := append([]Message(nil), tt.input...)
			assert.Equal(t, tt.want, FlattenToolTranscript(tt.input, describe, result))
			assert.Equal(t, before, tt.input, "input must not be modified")
		})
	}
}
