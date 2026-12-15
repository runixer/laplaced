package calc

import "strings"

const hintFString = "build strings with fmt(x, 2) for numbers and + or print(a, b) to join."

// hints map error text to a fix. Models write Python; these are the
// Starlark differences they hit in the replay eval, each worded as the
// next action so the retry succeeds on the first try.
var hints = []struct{ needle, hint string }{
	{"got '**'", "Starlark has no ** operator: use pow(x, y)."},
	{"got import", "No imports: the math and time modules are already available."},
	{"got from", "No imports: the math and time modules are already available."},
	{"unknown conversion", "printf precision like %.2f is not supported: use fmt(x, 2) or round(x, 2)."},
	{"called recursively", "recursion is not supported: use a loop."},
	{"frozen", "values from earlier calculate calls are read-only: copy first, e.g. items = list(items)."},
}

// errorText builds the model-facing error: the interpreter's message, a hint
// when one matches, and whatever the program printed before failing.
func errorText(msg, printed string) string {
	var b strings.Builder
	b.WriteString("ERROR: ")
	b.WriteString(strings.TrimSpace(msg))
	for _, h := range hints {
		if strings.Contains(msg, h.needle) {
			b.WriteString("\nHINT: ")
			b.WriteString(h.hint)
			break
		}
	}
	if p := strings.TrimRight(printed, "\n"); p != "" {
		b.WriteString("\nOUTPUT BEFORE THE ERROR:\n")
		b.WriteString(p)
	}
	return b.String()
}
