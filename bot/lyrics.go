package bot

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Lyrics for the web panel, from LRCLIB (lrclib.net): free, no key. Looked up by
// the playing track's title and artist; results (including "none") are cached per
// track for the life of the process.
//
// ponytail: unbounded cache, one entry per distinct song played; an LRU if memory
// ever matters.

type lyricLine struct {
	T    int64  `json:"t"` // ms from the start
	Text string `json:"text"`
}

type lyrics struct {
	Synced []lyricLine `json:"synced,omitempty"`
	Plain  string      `json:"plain,omitempty"`
}

var lyricsCache sync.Map // track identifier -> *lyrics

var lrclibBase = "https://lrclib.net"

type lrclibHit struct {
	Duration     float64 `json:"duration"`
	Instrumental bool    `json:"instrumental"`
	PlainLyrics  string  `json:"plainLyrics"`
	SyncedLyrics string  `json:"syncedLyrics"`
}

// lyricsFor returns the lyrics for a track, or an empty *lyrics when LRCLIB has
// none. An error means LRCLIB couldn't be asked; it isn't cached.
func lyricsFor(ctx context.Context, id, title, artist string, length time.Duration) (*lyrics, error) {
	if v, ok := lyricsCache.Load(id); ok {
		return v.(*lyrics), nil
	}
	t, a := cleanTitle(title, artist)
	queries := []url.Values{{"track_name": {t}, "artist_name": {a}}}
	if left, right, ok := splitDash(t); ok {
		queries = append(queries, url.Values{"track_name": {right}, "artist_name": {left}})
	}
	queries = append(queries, url.Values{"q": {strings.TrimSpace(a + " " + t)}})

	out := &lyrics{}
	for _, q := range queries {
		if q.Get("artist_name") == "" && q.Has("artist_name") {
			continue
		}
		hits, err := lrclibSearch(ctx, q)
		if err != nil {
			return nil, err
		}
		if h := pickLyrics(hits, length); h != nil {
			out.Synced = parseLRC(h.SyncedLyrics)
			if len(out.Synced) == 0 {
				out.Plain = strings.TrimSpace(h.PlainLyrics)
			}
			break
		}
	}
	lyricsCache.Store(id, out)
	return out, nil
}

func lrclibSearch(ctx context.Context, q url.Values) ([]lrclibHit, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, lrclibBase+"/api/search?"+q.Encode(), nil)
	req.Header.Set("User-Agent", "sanya-music-bot")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("lrclib: status %d", resp.StatusCode)
	}
	var hits []lrclibHit
	return hits, json.NewDecoder(resp.Body).Decode(&hits)
}

// pickLyrics takes the first hit with lyrics whose length is within 15 s of the
// track's (any length if we don't know it), preferring synced ones. A video with
// a long intro gets nothing rather than lyrics out of step.
func pickLyrics(hits []lrclibHit, length time.Duration) *lrclibHit {
	var plain *lrclibHit
	for i := range hits {
		h := &hits[i]
		if h.Instrumental || (h.SyncedLyrics == "" && h.PlainLyrics == "") {
			continue
		}
		if length > 0 && math.Abs(h.Duration-length.Seconds()) > 15 {
			continue
		}
		if h.SyncedLyrics != "" {
			return h
		}
		if plain == nil {
			plain = h
		}
	}
	return plain
}

var lrcTag = regexp.MustCompile(`^\[(\d+):(\d+(?:\.\d+)?)\]`)

// parseLRC reads "[mm:ss.xx] text" lines (several tags per line allowed), sorted
// by time. Blank lines stay, as breaks between verses.
func parseLRC(s string) []lyricLine {
	var out []lyricLine
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		var times []int64
		for {
			m := lrcTag.FindStringSubmatch(line)
			if m == nil {
				break
			}
			min, _ := strconv.Atoi(m[1])
			sec, _ := strconv.ParseFloat(m[2], 64)
			times = append(times, int64(min)*60000+int64(sec*1000))
			line = line[len(m[0]):]
		}
		for _, t := range times {
			out = append(out, lyricLine{t, strings.TrimSpace(line)})
		}
	}
	// Stable insertion sort: lines are almost always already in order.
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].T < out[j-1].T; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

var (
	bracketed  = regexp.MustCompile(`\s*[(\[【][^)\]】]*[)\]】]`)
	featTail   = regexp.MustCompile(`(?i)\s+(feat\.?|ft\.?|featuring)\s.*$`)
	channelEnd = regexp.MustCompile(`(?i)\s*(- topic|vevo|official)$`)
)

// cleanTitle strips what YouTube adds around a song name: "(Official Video)",
// "[4K]", "feat. …", and " - Topic" / "VEVO" channel names.
func cleanTitle(title, artist string) (string, string) {
	t := featTail.ReplaceAllString(bracketed.ReplaceAllString(title, ""), "")
	a := channelEnd.ReplaceAllString(strings.TrimSpace(artist), "")
	return strings.TrimSpace(t), strings.TrimSpace(a)
}

// splitDash splits "Artist - Title" (also en/em dashes).
func splitDash(s string) (string, string, bool) {
	for _, sep := range []string{" - ", " – ", " — "} {
		if l, r, ok := strings.Cut(s, sep); ok && strings.TrimSpace(l) != "" && strings.TrimSpace(r) != "" {
			return strings.TrimSpace(l), strings.TrimSpace(r), true
		}
	}
	return "", "", false
}
