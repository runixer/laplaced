package tools

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// youTubeIDPattern matches a YouTube video id: exactly 11 characters from the
// URL-safe base64 alphabet. Anything else is not a video link (channel and
// playlist pages, search results, malformed ids).
var youTubeIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)

// youTubeVideo is a YouTube link reduced to what the watch_video tool needs.
type youTubeVideo struct {
	// ID is the 11-character video id. It is case-sensitive.
	ID string
	// StartSeconds is the t= / start= offset from the original link, 0 when
	// absent. Gemini has no clipping knob through OpenRouter, so it only
	// becomes a hint in the watch prompt.
	StartSeconds int
}

// CanonicalURL is the form sent to the model. Tracking parameters (si, is,
// feature, pp) and the offset are dropped: the request depends only on the id,
// and one canonical form keeps saved notes and citations consistent.
func (v youTubeVideo) CanonicalURL() string {
	return "https://www.youtube.com/watch?v=" + v.ID
}

// parseYouTubeURL extracts the video id from the URL shapes users paste:
// watch?v=, youtu.be/<id>, shorts/<id>, live/<id>, embed/<id>, v/<id>, on the
// www., m., music. and nocookie hosts. ok=false means the URL is not a link to
// one YouTube video.
func parseYouTubeURL(raw string) (youTubeVideo, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return youTubeVideo{}, false
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return youTubeVideo{}, false
	}

	host := strings.ToLower(u.Hostname())
	host = strings.TrimPrefix(host, "www.")
	host = strings.TrimPrefix(host, "m.")
	host = strings.TrimPrefix(host, "music.")

	var id string
	segments := strings.Split(strings.Trim(u.Path, "/"), "/")
	switch host {
	case "youtu.be":
		id = segments[0]
	case "youtube.com", "youtube-nocookie.com":
		switch {
		case len(segments) == 1 && segments[0] == "watch":
			id = u.Query().Get("v")
		case len(segments) >= 2:
			switch segments[0] {
			case "shorts", "live", "embed", "v":
				id = segments[1]
			}
		}
	default:
		return youTubeVideo{}, false
	}

	if !youTubeIDPattern.MatchString(id) {
		return youTubeVideo{}, false
	}
	return youTubeVideo{ID: id, StartSeconds: parseYouTubeOffset(u.Query())}, true
}

// isYouTubeURL reports whether raw points at a single YouTube video.
func isYouTubeURL(raw string) bool {
	_, ok := parseYouTubeURL(raw)
	return ok
}

// parseYouTubeOffset reads t= or start=. YouTube accepts plain seconds ("90",
// "90s") and the h/m/s form ("1m30s", "1h2m3s"). Unparseable values give 0.
func parseYouTubeOffset(q url.Values) int {
	raw := q.Get("t")
	if raw == "" {
		raw = q.Get("start")
	}
	raw = strings.ToLower(strings.TrimSpace(raw))
	if raw == "" {
		return 0
	}
	if n, err := strconv.Atoi(strings.TrimSuffix(raw, "s")); err == nil {
		if n < 0 {
			return 0
		}
		return n
	}

	total, num := 0, 0
	seenDigit := false
	for _, r := range raw {
		switch {
		case r >= '0' && r <= '9':
			num = num*10 + int(r-'0')
			seenDigit = true
		case r == 'h' || r == 'm' || r == 's':
			if !seenDigit {
				return 0
			}
			mult := map[rune]int{'h': 3600, 'm': 60, 's': 1}[r]
			total += num * mult
			num, seenDigit = 0, false
		default:
			return 0
		}
	}
	if seenDigit {
		return 0 // trailing digits without a unit, e.g. "1m30"
	}
	return total
}

// formatOffset renders seconds as mm:ss or h:mm:ss for the prompt hint.
func formatOffset(seconds int) string {
	h, m, s := seconds/3600, (seconds%3600)/60, seconds%60
	if h > 0 {
		return strconv.Itoa(h) + ":" + twoDigits(m) + ":" + twoDigits(s)
	}
	return twoDigits(m) + ":" + twoDigits(s)
}

func twoDigits(n int) string {
	if n < 10 {
		return "0" + strconv.Itoa(n)
	}
	return strconv.Itoa(n)
}
