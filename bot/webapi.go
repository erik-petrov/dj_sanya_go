package bot

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/disgoorg/disgolink/v3/disgolink"
	"github.com/disgoorg/disgolink/v3/lavalink"
	"github.com/disgoorg/snowflake/v2"
)

// The web panel's API: one state snapshot the page polls every second, and one
// endpoint per control.

// webTrack is a track as the panel shows it.
type webTrack struct {
	Title  string     `json:"title"`
	Artist string     `json:"artist,omitempty"`
	Length int64      `json:"length"` // ms; 0 for live streams
	URI    string     `json:"uri,omitempty"`
	ID     string     `json:"id"` // Lavalink identifier, to address queue edits
	Art    string     `json:"art,omitempty"`
	Source string     `json:"source"` // YouTube, YouTube Music, Spotify, SoundCloud, Link, File
	By     *webPerson `json:"by,omitempty"`
	At     int64      `json:"at,omitempty"` // recently played: start time, unix ms
}

type webPerson struct {
	Name   string `json:"name"`
	Avatar string `json:"avatar,omitempty"`
}

func (b *Bot) toWebTrack(guildID string, t lavalink.Track) webTrack {
	out := webTrack{Title: t.Info.Title, Artist: t.Info.Author, ID: t.Info.Identifier, URI: trackURI(t)}
	if !t.Info.IsStream {
		out.Length = int64(t.Info.Length)
	}
	switch t.Info.SourceName {
	case "youtube":
		out.Source = "YouTube"
		if strings.Contains(out.URI, "music.youtube.com") {
			out.Source = "YouTube Music"
		}
		out.Artist = strings.TrimSuffix(out.Artist, " - Topic")
	case "spotify":
		out.Source = "Spotify"
	case "soundcloud":
		out.Source = "SoundCloud"
	default:
		out.Source = "Link"
		if strings.Contains(out.URI, "discordapp") { // a file uploaded with /play
			out.Source = "File"
		}
	}
	if out.Artist == "Unknown artist" { // what Lavalink calls a plain audio file's author
		out.Artist = ""
	}
	if t.Info.ArtworkURL != nil && *t.Info.ArtworkURL != "" {
		out.Art = imgURL(*t.Info.ArtworkURL)
	} else if t.Info.SourceName == "youtube" {
		out.Art = imgURL("https://i.ytimg.com/vi/" + t.Info.Identifier + "/maxresdefault.jpg")
	}
	if by := requesterOf(t); by.ID != "" {
		p := webPerson{Name: by.Name}
		if m, err := b.s.State.Member(guildID, by.ID); err == nil && m.User != nil {
			p = webPerson{memberName(m), imgURL(m.AvatarURL("64"))}
		}
		if p.Name == "" {
			p.Name = b.speakerInfo(by.ID).username
		}
		out.By = &p
	}
	return out
}

func musicAvailable() bool {
	if LavalinkClient == nil {
		return false
	}
	n := LavalinkClient.BestNode()
	return n != nil && n.Status() == disgolink.StatusConnected
}

func (b *Bot) apiMe(w http.ResponseWriter, r *http.Request, sess *webSession) {
	type guildOut struct {
		ID   string `json:"id"`
		Name string `json:"name"`
		Icon string `json:"icon,omitempty"`
	}
	guilds := []guildOut{}
	for _, g := range b.s.State.Guilds { // only servers the user shares with the bot
		if sess.guilds[g.ID] {
			guilds = append(guilds, guildOut{g.ID, g.Name, imgURL(g.IconURL("64"))})
		}
	}
	writeJSON(w, map[string]any{
		"user":    sess.username,
		"avatar":  imgURL(sess.avatar),
		"guilds":  guilds,
		"staging": os.Getenv("VERSION") == "staging",
	})
}

// apiState is what the panel polls: the player, the voice channel and the
// queue. ?limit= caps how many queued tracks come back (the page shows more on
// request); the count and total length always cover the whole queue.
func (b *Bot) apiState(w http.ResponseWriter, r *http.Request, sess *webSession) {
	guildID, ok := guildParam(w, r, sess)
	if !ok {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	limit = min(max(limit, 4), 1000)

	out := map[string]any{"available": musicAvailable(), "volume": 100, "repeat": "off",
		"queue": []webTrack{}, "history": []webTrack{}, "listeners": []webPerson{}}
	if vs, err := b.s.State.VoiceState(guildID, sess.userID); err == nil && vs.ChannelID != "" {
		out["in_voice"] = true
	}
	if vs, err := b.s.State.VoiceState(guildID, b.s.State.User.ID); err == nil && vs.ChannelID != "" {
		if ch, err := b.s.State.Channel(vs.ChannelID); err == nil {
			out["channel"] = ch.Name
		}
		out["listeners"] = b.listeners(guildID, vs.ChannelID)
	}
	if LavalinkClient != nil {
		if p := LavalinkClient.ExistingPlayer(snowflake.MustParse(guildID)); p != nil {
			if t := p.Track(); t != nil {
				out["track"] = b.toWebTrack(guildID, *t)
				out["position"] = int64(p.Position())
				out["paused"] = p.Paused()
			}
			out["volume"] = p.Volume()
		}
		queue := LavalinkQueues.Get(guildID)
		out["repeat"] = map[QueueType]string{QueueTypeRepeatTrack: "track", QueueTypeRepeatQueue: "queue"}[queue.Type]
		if out["repeat"] == "" {
			out["repeat"] = "off"
		}
		tracks := queue.List()
		var total int64
		q := make([]webTrack, 0, min(limit, len(tracks)))
		for i, t := range tracks {
			if !t.Info.IsStream {
				total += int64(t.Info.Length)
			}
			if i < limit {
				q = append(q, b.toWebTrack(guildID, t))
			}
		}
		out["queue"], out["queue_total"], out["queue_ms"] = q, len(tracks), total
		h := []webTrack{}
		for _, p := range queue.History() {
			t := b.toWebTrack(guildID, p.Track)
			t.At = p.At.UnixMilli()
			h = append(h, t)
		}
		out["history"] = h
	}
	writeJSON(w, out)
}

// listeners lists the people (not bots) in a voice channel.
func (b *Bot) listeners(guildID, channelID string) []webPerson {
	g, err := b.s.State.Guild(guildID)
	if err != nil {
		return []webPerson{}
	}
	b.s.State.RLock()
	var ids []string
	for _, vs := range g.VoiceStates {
		if vs.ChannelID == channelID {
			ids = append(ids, vs.UserID)
		}
	}
	b.s.State.RUnlock()
	out := []webPerson{}
	for _, id := range ids {
		if m, err := b.s.State.Member(guildID, id); err == nil && m.User != nil {
			if !m.User.Bot {
				out = append(out, webPerson{memberName(m), imgURL(m.AvatarURL("64"))})
			}
		} else if info := b.speakerInfo(id); !info.isBot && info.username != "" {
			out = append(out, webPerson{Name: info.username})
		}
	}
	return out
}

// apiPlay plays (or queues) a search or link and says what happened. It waits
// for the lookup, which can take ~20 s when the Latin-spelling retry kicks in.
func (b *Bot) apiPlay(w http.ResponseWriter, r *http.Request, sess *webSession) {
	guildID, ok := guildParam(w, r, sess)
	if !ok {
		return
	}
	var body struct {
		Query string `json:"query"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	query := strings.TrimSpace(body.Query)
	if query == "" {
		http.Error(w, "empty query", http.StatusBadRequest)
		return
	}
	if !musicAvailable() {
		http.Error(w, "music unavailable", http.StatusServiceUnavailable)
		return
	}
	vs, err := b.s.State.VoiceState(guildID, sess.userID)
	if err != nil || vs.ChannelID == "" {
		http.Error(w, "join a voice channel first", http.StatusConflict)
		return
	}
	writeJSON(w, b.playQuery(guildID, vs.ChannelID, query, "", requester{sess.userID, sess.username}))
}

func (b *Bot) apiSearch(w http.ResponseWriter, r *http.Request, sess *webSession) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" || LavalinkClient == nil {
		writeJSON(w, []any{})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	results, err := searchTracks(ctx, q)
	if err != nil && len(results) == 0 {
		http.Error(w, "search failed", http.StatusBadGateway)
		return
	}
	out := make([]webTrack, 0, min(len(results), 10))
	for _, t := range results[:min(len(results), 10)] {
		out = append(out, b.toWebTrack("", t))
	}
	writeJSON(w, out)
}

// player returns the guild's player, or answers 409 when nothing is loaded.
func player(w http.ResponseWriter, guildID string) disgolink.Player {
	if LavalinkClient != nil {
		if p := LavalinkClient.ExistingPlayer(snowflake.MustParse(guildID)); p != nil {
			return p
		}
	}
	http.Error(w, "nothing playing", http.StatusConflict)
	return nil
}

// done answers 204, or 502 if the player update failed.
func done(w http.ResponseWriter, err error) {
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (b *Bot) apiSkip(w http.ResponseWriter, r *http.Request, sess *webSession) {
	if guildID, ok := guildParam(w, r, sess); ok && player(w, guildID) != nil {
		done(w, b.SkipLavalink(guildID))
	}
}

// apiStop also works with nothing loaded: it still takes the bot out of voice.
func (b *Bot) apiStop(w http.ResponseWriter, r *http.Request, sess *webSession) {
	guildID, ok := guildParam(w, r, sess)
	if !ok {
		return
	}
	if LavalinkClient == nil {
		http.Error(w, "music unavailable", http.StatusServiceUnavailable)
		return
	}
	done(w, b.StopLavalink(guildID))
}

func (b *Bot) apiRepeat(w http.ResponseWriter, r *http.Request, sess *webSession) {
	guildID, ok := guildParam(w, r, sess)
	if !ok {
		return
	}
	var body struct {
		Mode string `json:"mode"` // off, queue, track
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	mode, known := map[string]QueueType{"off": QueueTypeNormal, "queue": QueueTypeRepeatQueue, "track": QueueTypeRepeatTrack}[body.Mode]
	if !known {
		http.Error(w, "mode must be off, queue or track", http.StatusBadRequest)
		return
	}
	b.SetRepeat(guildID, mode)
	w.WriteHeader(http.StatusNoContent)
}

func (b *Bot) apiPause(w http.ResponseWriter, r *http.Request, sess *webSession) {
	guildID, ok := guildParam(w, r, sess)
	if !ok || player(w, guildID) == nil {
		return
	}
	var body struct {
		Paused bool `json:"paused"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	done(w, b.PauseLavalink(guildID, body.Paused))
}

func (b *Bot) apiSeek(w http.ResponseWriter, r *http.Request, sess *webSession) {
	guildID, ok := guildParam(w, r, sess)
	if !ok {
		return
	}
	p := player(w, guildID)
	if p == nil {
		return
	}
	var body struct {
		Ms int64 `json:"ms"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	t := p.Track()
	if t == nil {
		http.Error(w, "nothing playing", http.StatusConflict)
		return
	}
	ms := max(body.Ms, 0)
	if length := int64(t.Info.Length); length > 0 && ms > length {
		ms = length
	}
	done(w, p.Update(context.TODO(), lavalink.WithPosition(lavalink.Duration(ms))))
}

// apiVolume sets the player's volume for everyone in the channel, 0–150 %.
func (b *Bot) apiVolume(w http.ResponseWriter, r *http.Request, sess *webSession) {
	guildID, ok := guildParam(w, r, sess)
	if !ok {
		return
	}
	p := player(w, guildID)
	if p == nil {
		return
	}
	var body struct {
		Volume int `json:"volume"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	done(w, p.Update(context.TODO(), lavalink.WithVolume(min(max(body.Volume, 0), 150))))
}

// apiQueueEdit handles /api/queue/{remove,next,clear,shuffle}. remove and next
// name the track by position and identifier, and get 409 if the queue moved.
func (b *Bot) apiQueueEdit(w http.ResponseWriter, r *http.Request, sess *webSession) {
	guildID, ok := guildParam(w, r, sess)
	if !ok {
		return
	}
	queue := LavalinkQueues.Get(guildID)
	var body struct {
		Index int    `json:"index"`
		ID    string `json:"id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch strings.TrimPrefix(r.URL.Path, "/api/queue/") {
	case "clear":
		queue.Clear()
	case "shuffle":
		queue.Shuffle()
	case "remove":
		ok = queue.Remove(body.Index, body.ID)
	case "next":
		ok = queue.MoveToFront(body.Index, body.ID)
	default:
		http.NotFound(w, r)
		return
	}
	if !ok {
		http.Error(w, "the queue changed", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// apiLyrics returns the current track's lyrics: {synced:[{t,text}]}, {plain}, or
// {} when there are none.
func (b *Bot) apiLyrics(w http.ResponseWriter, r *http.Request, sess *webSession) {
	guildID, ok := guildParam(w, r, sess)
	if !ok {
		return
	}
	p := player(w, guildID)
	if p == nil {
		return
	}
	t := p.Track()
	if t == nil {
		http.Error(w, "nothing playing", http.StatusConflict)
		return
	}
	var length time.Duration
	if !t.Info.IsStream {
		length = time.Duration(t.Info.Length) * time.Millisecond
	}
	wt := b.toWebTrack(guildID, *t)
	l, err := lyricsFor(r.Context(), t.Info.Identifier, wt.Title, wt.Artist, length)
	if err != nil {
		http.Error(w, "lyrics unavailable", http.StatusBadGateway)
		return
	}
	writeJSON(w, l)
}

// ---- image proxy ----

// imgURL routes an image through /img: inside the Activity, Discord only lets
// the page load images from our own origin.
func imgURL(u string) string {
	if u == "" {
		return ""
	}
	return "/img?u=" + url.QueryEscape(u)
}

// imgHostOK limits /img to the image CDNs artwork and avatars come from, so it
// can't be used to fetch anything else.
func imgHostOK(host string) bool {
	switch host {
	case "i.ytimg.com", "i.scdn.co", "cdn.discordapp.com", "media.discordapp.net":
		return true
	}
	for _, suffix := range []string{".googleusercontent.com", ".ggpht.com", ".sndcdn.com", ".scdn.co", ".spotifycdn.com"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}

var imgClient = &http.Client{
	Timeout: 8 * time.Second,
	CheckRedirect: func(r *http.Request, _ []*http.Request) error {
		if r.URL.Scheme != "https" || !imgHostOK(r.URL.Hostname()) {
			return http.ErrUseLastResponse
		}
		return nil
	},
}

// webImage proxies an allowed image. No login: <img> tags can't send the
// Activity's session header, and the images are public anyway. YouTube has no
// maxresdefault for older videos, so those fall back to mqdefault (16:9, no
// letterbox bars, unlike hqdefault).
func webImage(w http.ResponseWriter, r *http.Request) {
	u, err := url.Parse(r.URL.Query().Get("u"))
	if err != nil || u.Scheme != "https" || !imgHostOK(u.Hostname()) {
		http.Error(w, "image not allowed", http.StatusBadRequest)
		return
	}
	tries := []string{u.String()}
	if u.Hostname() == "i.ytimg.com" {
		if dir, file, ok := cutLast(u.Path, "/"); ok && strings.HasPrefix(dir, "/vi/") && file == "maxresdefault.jpg" {
			tries = append(tries, "https://i.ytimg.com"+dir+"/mqdefault.jpg")
		}
	}
	for _, src := range tries {
		req, _ := http.NewRequestWithContext(r.Context(), http.MethodGet, src, nil)
		resp, err := imgClient.Do(req)
		if err != nil {
			continue
		}
		ctype := resp.Header.Get("Content-Type")
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(ctype, "image/") {
			resp.Body.Close()
			continue
		}
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("Cache-Control", "public, max-age=604800")
		_, _ = io.Copy(w, io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		return
	}
	http.Error(w, "image unavailable", http.StatusBadGateway)
}

func cutLast(s, sep string) (before, after string, found bool) {
	if i := strings.LastIndex(s, sep); i >= 0 {
		return s[:i], s[i+len(sep):], true
	}
	return s, "", false
}
