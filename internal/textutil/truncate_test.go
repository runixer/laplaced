package textutil

import (
	"strconv"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
)

func TestTruncateRunes(t *testing.T) {
	tests := []struct {
		name   string
		s      string
		max    int
		suffix string
		want   string
	}{
		{"shorter than max", "hello", 10, "...", "hello"},
		{"exactly max", "hello", 5, "...", "hello"},
		{"truncated ascii", "hello world", 5, "...", "hello..."},
		{"empty string", "", 5, "...", ""},
		{"cyrillic truncated on rune boundary", "привет мир", 6, "...", "привет..."},
		{"cyrillic shorter than max", "привет", 10, "...", "привет"},
		{"emoji truncated", "🎤🎤🎤🎤", 2, "…", "🎤🎤…"},
		{"empty suffix", "hello world", 5, "", "hello"},
		{"zero max", "hello", 0, "...", "..."},
		{"negative max", "hello", -1, "...", "..."},
		{"exactly max multibyte", "привет", 6, "...", "привет"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := TruncateRunes(tt.s, tt.max, tt.suffix)
			assert.Equal(t, tt.want, got)
			assert.True(t, utf8.ValidString(got), "result must remain valid UTF-8")
		})
	}
}

func TestTruncateMiddle(t *testing.T) {
	marker := func(omitted, total int) string {
		return "\n\n[... truncated: " + itoa(omitted) + " of " + itoa(total) + " characters omitted ...]\n\n"
	}
	tests := []struct {
		name        string
		s           string
		max         int
		want        string
		wantOmitted int
	}{
		{"shorter than max", "hello", 10, "hello", 0},
		{"exactly max", "hello", 5, "hello", 0},
		{"multibyte fits by runes", "привет", 6, "привет", 0},
		{"ascii keeps head and tail", "abcdefghij0123456789", 10, "abcdefgh" + marker(10, 20) + "89", 10},
		{"cyrillic cut on rune boundaries", "абвгдеёжзийклмнопрст", 10, "абвгдеёж" + marker(10, 20) + "ст", 10},
		{"zero max keeps only the marker", "hello", 0, marker(5, 5), 5},
		{"negative max behaves like zero", "hello", -3, marker(5, 5), 5},
		{"empty string with negative max stays empty", "", -1, "", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, omitted := TruncateMiddle(tt.s, tt.max)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.wantOmitted, omitted)
			assert.True(t, utf8.ValidString(got))
		})
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
