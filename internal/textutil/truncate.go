// Package textutil provides small string helpers shared across packages.
package textutil

import (
	"fmt"
	"unicode/utf8"
)

// TruncateRunes caps s at max runes, appending suffix when it was cut.
// Truncation happens on rune (not byte) boundaries: much of the bot's
// content is Russian, and a byte-level slice can split a multibyte rune
// and corrupt the tail.
//
// Allocation-free until the cut: callers pass multi-megabyte strings on hot
// paths (serialized LLM request bodies with base64 media), where a
// []rune(s) conversion would transiently cost ~4x the input size.
func TruncateRunes(s string, max int, suffix string) string {
	if len(s) <= max {
		return s // max runes always span at least max bytes — nothing to cut
	}
	if max <= 0 {
		return suffix
	}
	count := 0
	for i := range s { // i walks rune start offsets
		if count == max {
			return s[:i] + suffix
		}
		count++
	}
	return s // exactly max runes (multibyte), no cut needed
}

// TruncateMiddle caps s at max runes by keeping its head (four fifths of the
// budget) and its tail and replacing the middle with a marker that says how
// many characters were left out. It returns s unchanged and 0 when s fits,
// otherwise the shortened text and the number of omitted runes. The marker
// itself is not counted against max.
//
// Head and tail both survive because the inlined texts are typically logs,
// CSV exports and source files: the head carries headers and definitions,
// the tail the most recent entries. Cuts fall on rune boundaries.
func TruncateMiddle(s string, max int) (string, int) {
	if len(s) <= max {
		return s, 0 // max runes always span at least max bytes
	}
	total := utf8.RuneCountInString(s)
	if total <= max {
		return s, 0
	}
	if max < 0 {
		max = 0
	}
	head := max * 4 / 5
	tailStart := total - (max - head) // rune index where the kept tail begins
	headEnd, tailOff := len(s), len(s)
	n := 0
	for i := range s {
		if n == head {
			headEnd = i
		}
		if n == tailStart {
			tailOff = i
			break
		}
		n++
	}
	omitted := total - max
	return s[:headEnd] + fmt.Sprintf("\n\n[... truncated: %d of %d characters omitted ...]\n\n", omitted, total) + s[tailOff:], omitted
}
