package bot

import (
	"context"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/disgoorg/disgolink/v3/lavalink"
)

func tr(id string) lavalink.Track { return lavalink.Track{Info: lavalink.TrackInfo{Identifier: id}} }

func ids(ts []lavalink.Track) (out []string) {
	for _, t := range ts {
		out = append(out, t.Info.Identifier)
	}
	return
}

// Queue edits address a track by position and identifier and refuse when the
// queue has moved underneath the panel.
func TestQueueEdits(t *testing.T) {
	q := &LavalinkQueue{}
	q.Add(tr("a"), tr("b"), tr("c"), tr("d"))
	if !q.MoveToFront(2, "c") || !reflect.DeepEqual(ids(q.List()), []string{"c", "a", "b", "d"}) {
		t.Fatalf("play next: %v", ids(q.List()))
	}
	if q.MoveToFront(2, "c") || q.Remove(9, "a") || q.Remove(-1, "a") {
		t.Fatal("stale or out-of-range edit must be refused")
	}
	if !q.Remove(1, "a") || !reflect.DeepEqual(ids(q.List()), []string{"c", "b", "d"}) {
		t.Fatalf("remove: %v", ids(q.List()))
	}
	q.Shuffle()
	if len(q.List()) != 3 {
		t.Fatal("shuffle lost tracks")
	}
}

func TestHistory(t *testing.T) {
	q := &LavalinkQueue{}
	for i := 0; i < maxHistory+5; i++ {
		q.noteStarted(tr(string(rune('a' + i))))
	}
	q.noteStarted(q.History()[0].Track) // repeat-track loop: counted once
	h := q.History()
	if len(h) != maxHistory || h[0].Track.Info.Identifier != string(rune('a'+maxHistory+4)) || h[1].Track.Info.Identifier == h[0].Track.Info.Identifier {
		t.Fatalf("history: %d entries, newest %q", len(h), h[0].Track.Info.Identifier)
	}
}

func TestRequesterRoundTrip(t *testing.T) {
	by := requester{"42", "sasha"}
	if got := requesterOf(tagged(tr("x"), by)); got != by {
		t.Fatalf("got %+v", got)
	}
	if got := requesterOf(tr("x")); got != (requester{}) {
		t.Fatalf("untagged track: %+v", got)
	}
}

func TestParseLRC(t *testing.T) {
	got := parseLRC("[ar:x]\n[00:12.50] Первая\n[01:02.00][00:05.00] Припев\n[00:20.10]\n")
	want := []lyricLine{{5000, "Припев"}, {12500, "Первая"}, {20100, ""}, {62000, "Припев"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestCleanTitle(t *testing.T) {
	for _, c := range []struct{ title, artist, t, a string }{
		{"Кино - Группа крови (Official Video) [4K]", "КИНО - Topic", "Кино - Группа крови", "КИНО"},
		{"Du Hast feat. Someone", "RammsteinVEVO", "Du Hast", "Rammstein"},
		{"Blinding Lights", "The Weeknd", "Blinding Lights", "The Weeknd"},
	} {
		if gt, ga := cleanTitle(c.title, c.artist); gt != c.t || ga != c.a {
			t.Errorf("cleanTitle(%q, %q) = %q, %q", c.title, c.artist, gt, ga)
		}
	}
	if l, r, ok := splitDash("Кино — Группа крови"); !ok || l != "Кино" || r != "Группа крови" {
		t.Errorf("splitDash: %q %q %v", l, r, ok)
	}
}

// lyricsFor prefers synced lyrics of the right length and caches the answer.
func TestLyricsFor(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Write([]byte(`[{"duration":400,"syncedLyrics":"[00:01.00] wrong song"},
			{"duration":200,"plainLyrics":"plain only"},
			{"duration":201,"syncedLyrics":"[00:01.00] right"}]`))
	}))
	defer srv.Close()
	old := lrclibBase
	lrclibBase = srv.URL
	defer func() { lrclibBase = old }()

	for i := 0; i < 2; i++ {
		l, err := lyricsFor(context.Background(), "test-id", "Song", "Artist", 200*time.Second)
		if err != nil || len(l.Synced) != 1 || l.Synced[0].Text != "right" {
			t.Fatalf("got %+v, %v", l, err)
		}
	}
	if calls != 1 {
		t.Fatalf("want 1 LRCLIB call (cached), got %d", calls)
	}
}

// The panel's files are embedded and served from /.
func TestWebStatic(t *testing.T) {
	static, _ := fs.Sub(webFiles, "web")
	h := http.FileServerFS(static)
	for path, want := range map[string]string{"/": "<title>Sanya</title>", "/manifest.json": `"short_name": "Sanya"`, "/discord-sdk.js": "DiscordSDK"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
		if rr.Code != 200 || !strings.Contains(rr.Body.String(), want) {
			t.Errorf("GET %s: %d, missing %q", path, rr.Code, want)
		}
	}
	for _, path := range []string{"/inter.woff2", "/icon.png", "/icon.svg"} {
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, httptest.NewRequest("GET", path, nil))
		if rr.Code != 200 || rr.Body.Len() == 0 {
			t.Errorf("GET %s: %d", path, rr.Code)
		}
	}
}

func TestImgHostOK(t *testing.T) {
	for host, want := range map[string]bool{
		"i.ytimg.com": true, "lh3.googleusercontent.com": true, "i.scdn.co": true,
		"i1.sndcdn.com": true, "cdn.discordapp.com": true,
		"evil.com": false, "ytimg.com.evil.com": false, "localhost": false, "169.254.169.254": false,
	} {
		if imgHostOK(host) != want {
			t.Errorf("imgHostOK(%q) != %v", host, want)
		}
	}
	rr := httptest.NewRecorder()
	webImage(rr, httptest.NewRequest("GET", "/img?u="+imgURL("http://i.ytimg.com/x.jpg")[7:], nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("plain http must be refused, got %d", rr.Code)
	}
}
