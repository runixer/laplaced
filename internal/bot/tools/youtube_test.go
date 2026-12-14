package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseYouTubeURL(t *testing.T) {
	tests := []struct {
		name      string
		raw       string
		wantID    string
		wantStart int
		wantOK    bool
	}{
		{"watch", "https://www.youtube.com/watch?v=AbCdEfGhIjK", "AbCdEfGhIjK", 0, true},
		{"watch with extra params", "https://www.youtube.com/watch?feature=share&v=AbCdEfGhIjK&pp=abc", "AbCdEfGhIjK", 0, true},
		{"short link with share token", "https://youtu.be/AbCdEfGhIjK?is=shareToken123", "AbCdEfGhIjK", 0, true},
		{"short link with si", "https://youtu.be/Xy_9-Zq8WvU?si=trackingToken", "Xy_9-Zq8WvU", 0, true},
		{"shorts without www", "https://youtube.com/shorts/Sh0rtVide0A?is=shareToken456", "Sh0rtVide0A", 0, true},
		{"mobile host", "https://m.youtube.com/watch?v=Pub1icVid0B", "Pub1icVid0B", 0, true},
		{"music host", "https://music.youtube.com/watch?v=Pub1icVid0B", "Pub1icVid0B", 0, true},
		{"live", "https://www.youtube.com/live/Pub1icVid0B?feature=shared", "Pub1icVid0B", 0, true},
		{"embed nocookie", "https://www.youtube-nocookie.com/embed/Pub1icVid0B", "Pub1icVid0B", 0, true},
		{"no scheme", "youtu.be/Pub1icVid0B", "Pub1icVid0B", 0, true},
		{"surrounding spaces", "  https://youtu.be/Pub1icVid0B  ", "Pub1icVid0B", 0, true},
		{"mixed-case host", "https://WWW.YouTube.com/watch?v=Pub1icVid0B", "Pub1icVid0B", 0, true},
		{"offset seconds", "https://youtu.be/Pub1icVid0B?t=90", "Pub1icVid0B", 90, true},
		{"offset with s suffix", "https://www.youtube.com/watch?v=Pub1icVid0B&t=90s", "Pub1icVid0B", 90, true},
		{"offset h m s", "https://www.youtube.com/watch?v=Pub1icVid0B&t=1h2m3s", "Pub1icVid0B", 3723, true},
		{"offset via start", "https://www.youtube.com/embed/Pub1icVid0B?start=45", "Pub1icVid0B", 45, true},
		{"garbage offset ignored", "https://youtu.be/Pub1icVid0B?t=abc", "Pub1icVid0B", 0, true},
		{"offset without trailing unit ignored", "https://youtu.be/Pub1icVid0B?t=1m30", "Pub1icVid0B", 0, true},

		{"channel page", "https://www.youtube.com/@somechannel", "", 0, false},
		{"playlist", "https://www.youtube.com/playlist?list=PL123", "", 0, false},
		{"search results", "https://www.youtube.com/results?search_query=knit", "", 0, false},
		{"watch without v", "https://www.youtube.com/watch?list=PL123", "", 0, false},
		{"id too short", "https://youtu.be/abc", "", 0, false},
		{"id with bad chars", "https://youtu.be/abc$efghijk", "", 0, false},
		{"bare short host", "https://youtu.be/", "", 0, false},
		{"lookalike host", "https://youtube.com.evil.example/watch?v=Pub1icVid0B", "", 0, false},
		{"other site", "https://vimeo.com/123456789", "", 0, false},
		{"ftp scheme", "ftp://youtu.be/Pub1icVid0B", "", 0, false},
		{"empty", "", "", 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseYouTubeURL(tt.raw)
			assert.Equal(t, tt.wantOK, ok)
			if !tt.wantOK {
				return
			}
			assert.Equal(t, tt.wantID, got.ID)
			assert.Equal(t, tt.wantStart, got.StartSeconds)
			assert.Equal(t, "https://www.youtube.com/watch?v="+tt.wantID, got.CanonicalURL())
		})
	}
}

func TestFormatOffset(t *testing.T) {
	tests := []struct {
		seconds int
		want    string
	}{
		{5, "00:05"},
		{90, "01:30"},
		{3723, "1:02:03"},
	}
	for _, tt := range tests {
		assert.Equal(t, tt.want, formatOffset(tt.seconds))
	}
}

func TestIsNotesName(t *testing.T) {
	tests := []struct {
		name string
		file string
		want bool
	}{
		{"full notes", "youtube_AbCdEfGhIjK.md", true},
		{"rewatch notes", "youtube_AbCdEfGhIjK_20261214T120000Z.md", true},
		{"other extension", "youtube_AbCdEfGhIjK.txt", false},
		{"different id with same prefix", "youtube_AbCdEfGhIjKX.md", false},
		{"unrelated", "notes.md", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isNotesName(tt.file, "AbCdEfGhIjK"))
		})
	}
}
