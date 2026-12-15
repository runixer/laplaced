package reranker

import (
	"strconv"
	"strings"

	"github.com/runixer/laplaced/internal/llm"
)

// flattenToolTranscript rewrites the reranker's get_topics_content rounds as
// plain conversation for a request that offers no tools (see
// llm.FlattenToolTranscript for why). Each assistant tool call becomes a line
// naming the requested topics; each tool result becomes a user message with
// the loaded content under resultHeader.
func flattenToolTranscript(messages []llm.Message, requestedLine func(topics string) string, resultHeader string) []llm.Message {
	return llm.FlattenToolTranscript(messages,
		func(calls []llm.ToolCall) string {
			requests := make([]string, len(calls))
			for i, tc := range calls {
				requests[i] = describeToolRequest(tc)
			}
			return requestedLine(strings.Join(requests, "; "))
		},
		func(_ llm.ToolCall, content string) string {
			return resultHeader + "\n\n" + content
		},
	)
}

// describeToolRequest lists the topic IDs of one get_topics_content call, or
// falls back to its raw arguments when they do not parse.
func describeToolRequest(tc llm.ToolCall) string {
	ids, err := parseToolCallIDs(tc.Function.Arguments)
	if err != nil || len(ids) == 0 {
		return tc.Function.Arguments
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = "Topic:" + strconv.FormatInt(id, 10)
	}
	return strings.Join(parts, ", ")
}
