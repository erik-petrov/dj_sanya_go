package bot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/disgoorg/disgolink/v3/disgolink"
	"github.com/disgoorg/disgolink/v3/lavalink"
	"github.com/disgoorg/snowflake/v2"
)

// LavalinkClient is the disgolink client used to talk to the Lavalink node. It
// stays nil until a node is successfully connected in setupLavalink; while nil
// the music commands reply that playback is unavailable.
var LavalinkClient disgolink.Client

// LavalinkQueues holds the per-guild track queue for Lavalink playback.
var LavalinkQueues = &QueueManager{queues: make(map[string]*LavalinkQueue)}

// announceChannels maps a guild ID to the text channel where /play was last
// used, so "now playing" messages for that guild go to the right place.
var announceChannels sync.Map

var (
	// urlPattern matches anything that already looks like a URL.
	urlPattern = regexp.MustCompile(`^https?://[-a-zA-Z0-9+&@#/%?=~_|!:,.;]*[-a-zA-Z0-9+&@#/%=~_|]?`)
	// searchPattern matches Lavalink search prefixes such as "ytsearch:", "ytmsearch:" or "scsearch:".
	searchPattern = regexp.MustCompile(`^([a-z]{2,4})search:(.+)`)
)

// respond replies to a slash-command interaction with a plain text message.
// The reply is shown in the same channel the interaction was triggered in,
// which is the default behaviour of an interaction response.
func respond(s *discordgo.Session, i *discordgo.InteractionCreate, content string) {
	err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{
			Content: content,
		},
	})
	if err != nil {
		log.Println("error responding to interaction:", err)
	}
}

// sendToChannel posts a standalone message in the same channel the interaction
// happened in, independent of the interaction's response lifecycle.
func sendToChannel(s *discordgo.Session, i *discordgo.InteractionCreate, content string) {
	if _, err := s.ChannelMessageSend(i.ChannelID, content); err != nil {
		log.Println("error sending message to channel:", err)
	}
}

// QueueType controls how the queue behaves once a track finishes.
type QueueType string

const (
	QueueTypeNormal      QueueType = "normal"
	QueueTypeRepeatTrack QueueType = "repeat_track"
	QueueTypeRepeatQueue QueueType = "repeat_queue"
)

// LavalinkQueue is a single guild's queue of Lavalink tracks.
type LavalinkQueue struct {
	mu        sync.Mutex
	tracks    []lavalink.Track
	Type      QueueType
	fails     int       // consecutive playback failures; reset on a clean finish
	startedAt time.Time // when the current track began playing; zero when none

	// Stream-403 retry state for the current track (see onTrackException).
	retryID      string            // track identifier the retries belong to
	retries      int               // retries used for retryID
	retryPos     lavalink.Duration // where to resume
	retryPending bool              // a retry is queued for onTrackEnd to perform

	fallback *trackFallback // SoundCloud search queued for a track YouTube won't play

	history []playedTrack // newest first, at most maxHistory; for the web panel
}

// playedTrack is one entry of a guild's recently-played list.
type playedTrack struct {
	Track lavalink.Track
	At    time.Time
}

const maxHistory = 20

// noteStarted records a track start in the recently-played list. A track looping
// on repeat counts once.
func (q *LavalinkQueue) noteStarted(t lavalink.Track) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.history) > 0 && q.history[0].Track.Info.Identifier == t.Info.Identifier {
		return
	}
	q.history = append([]playedTrack{{t, time.Now()}}, q.history...)
	if len(q.history) > maxHistory {
		q.history = q.history[:maxHistory]
	}
}

// History returns a copy of the recently-played list, newest first.
func (q *LavalinkQueue) History() []playedTrack {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]playedTrack(nil), q.history...)
}

// at reports whether queue position i holds the track with identifier id. The
// panel sends both, so an edit can't hit a different track after the queue moved.
func (q *LavalinkQueue) at(i int, id string) bool {
	return i >= 0 && i < len(q.tracks) && q.tracks[i].Info.Identifier == id
}

// Remove drops the track at position i if it is still the one with identifier id.
func (q *LavalinkQueue) Remove(i int, id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.at(i, id) {
		return false
	}
	q.tracks = append(q.tracks[:i], q.tracks[i+1:]...)
	return true
}

// MoveToFront makes the track at position i (still identifier id) play next.
func (q *LavalinkQueue) MoveToFront(i int, id string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.at(i, id) {
		return false
	}
	t := q.tracks[i]
	copy(q.tracks[1:i+1], q.tracks[:i])
	q.tracks[0] = t
	return true
}

// Shuffle puts the queued tracks in random order.
func (q *LavalinkQueue) Shuffle() {
	q.mu.Lock()
	defer q.mu.Unlock()
	rand.Shuffle(len(q.tracks), func(i, j int) { q.tracks[i], q.tracks[j] = q.tracks[j], q.tracks[i] })
}

// requester is who asked for a track: shown as "Queued by" in the web panel.
// Carried in the track's userData, which Lavalink hands back with the player.
type requester struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// tagged returns the track marked as requested by by (unchanged if by is empty).
func tagged(t lavalink.Track, by requester) lavalink.Track {
	if by.ID == "" {
		return t
	}
	if out, err := t.WithUserData(map[string]requester{"by": by}); err == nil {
		return out
	}
	return t
}

// requesterOf reads back the requester set by tagged; empty when unknown.
func requesterOf(t lavalink.Track) requester {
	var d struct {
		By requester `json:"by"`
	}
	if len(t.UserData) > 0 {
		_ = json.Unmarshal([]byte(t.UserData), &d)
	}
	return d.By
}

// memberRequester names an interaction's user the way the server shows them.
func memberRequester(m *discordgo.Member) requester {
	if m == nil || m.User == nil {
		return requester{}
	}
	return requester{m.User.ID, memberName(m)}
}

// memberName is a member's server nickname, else display name, else username.
func memberName(m *discordgo.Member) string {
	switch {
	case m.Nick != "":
		return m.Nick
	case m.User.GlobalName != "":
		return m.User.GlobalName
	}
	return m.User.Username
}

// userRequester resolves a user ID (voice commands, the Spotify hook) through
// the member cache; the ID alone still works if they aren't cached.
func (b *Bot) userRequester(guildID, userID string) requester {
	if userID == "" {
		return requester{}
	}
	if m, err := b.s.State.Member(guildID, userID); err == nil && m.User != nil {
		return requester{userID, memberName(m)}
	}
	return requester{ID: userID}
}

// playResult says what a play request did, for the web panel's messages.
type playResult struct {
	Status   string `json:"status"` // playing, queued, playlist, notfound, error
	Title    string `json:"title,omitempty"`
	Position int    `json:"position,omitempty"` // queue position when queued
	Count    int    `json:"count,omitempty"`    // tracks added from a playlist
	Playlist string `json:"playlist,omitempty"`
	Error    string `json:"error,omitempty"`
}

// trackFallback is a SoundCloud search queued for a track YouTube wouldn't play.
type trackFallback struct {
	query   string // SoundCloud search for the same song
	failMsg string // the error to show if SoundCloud has nothing either
}

// setFallback queues a SoundCloud fallback for onTrackEnd to perform.
func (q *LavalinkQueue) setFallback(fb trackFallback) {
	q.mu.Lock()
	q.fallback = &fb
	q.mu.Unlock()
}

// takeFallback consumes the queued fallback, if any.
func (q *LavalinkQueue) takeFallback() (trackFallback, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.fallback == nil {
		return trackFallback{}, false
	}
	fb := *q.fallback
	q.fallback = nil
	return fb, true
}

// takeRetry queues a resume-from-pos retry for the given track and reports whether
// one is allowed (at most maxStreamRetries per track; a new track starts fresh).
func (q *LavalinkQueue) takeRetry(id string, pos lavalink.Duration) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if id != q.retryID {
		q.retryID, q.retries = id, 0
	}
	if q.retries >= maxStreamRetries {
		return false
	}
	q.retries++
	q.retryPos, q.retryPending = pos, true
	return true
}

// pendingRetry consumes a retry queued by takeRetry, returning where to resume.
func (q *LavalinkQueue) pendingRetry() (lavalink.Duration, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.retryPending {
		return 0, false
	}
	q.retryPending = false
	return q.retryPos, true
}

// resetRetry clears the retry state once a track has really ended.
func (q *LavalinkQueue) resetRetry() {
	q.mu.Lock()
	q.retryID, q.retries, q.retryPos, q.retryPending = "", 0, 0, false
	q.mu.Unlock()
}

// noteResult records whether the last track succeeded (resets the failure streak)
// or failed (increments it), returning the current streak.
func (q *LavalinkQueue) noteResult(succeeded bool) int {
	q.mu.Lock()
	defer q.mu.Unlock()
	if succeeded {
		q.fails = 0
	} else {
		q.fails++
	}
	return q.fails
}

// markStarted records that the current track just began playing (from TrackStart).
// It also drops any fallback still queued for an earlier track (e.g. one stopped
// mid-failure), so it can't fire for the wrong song.
func (q *LavalinkQueue) markStarted() {
	q.mu.Lock()
	q.startedAt = time.Now()
	q.fallback = nil
	q.mu.Unlock()
}

// playedAtLeast reports whether the current track has been playing for at least d.
func (q *LavalinkQueue) playedAtLeast(d time.Duration) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return !q.startedAt.IsZero() && time.Since(q.startedAt) >= d
}

// clearStarted forgets the current track's start time (it has ended; the next
// track sets its own via markStarted). Prevents a track that never started from
// inheriting the previous one's elapsed time.
func (q *LavalinkQueue) clearStarted() {
	q.mu.Lock()
	q.startedAt = time.Time{}
	q.mu.Unlock()
}

func (q *LavalinkQueue) Add(tracks ...lavalink.Track) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.tracks = append(q.tracks, tracks...)
}

// Next pops the next track off the front of the queue.
func (q *LavalinkQueue) Next() (lavalink.Track, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.tracks) == 0 {
		return lavalink.Track{}, false
	}
	track := q.tracks[0]
	q.tracks = q.tracks[1:]
	return track, true
}

func (q *LavalinkQueue) Clear() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.tracks = nil
}

// List returns a copy of the queued tracks, safe to range over.
func (q *LavalinkQueue) List() []lavalink.Track {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]lavalink.Track(nil), q.tracks...)
}

// QueueManager owns the queues for every guild the bot plays in.
type QueueManager struct {
	mu     sync.Mutex
	queues map[string]*LavalinkQueue
}

// Get returns the guild's queue, creating an empty one on first use.
func (m *QueueManager) Get(guildID string) *LavalinkQueue {
	m.mu.Lock()
	defer m.mu.Unlock()
	queue, ok := m.queues[guildID]
	if !ok {
		queue = &LavalinkQueue{Type: QueueTypeNormal}
		m.queues[guildID] = queue
	}
	return queue
}

func (m *QueueManager) Delete(guildID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.queues, guildID)
}

// setupLavalink builds the disgolink client, registers the player event
// listeners, wires Discord voice updates through to Lavalink and connects to
// the node described by the LAVALINK_* environment variables. If no node is
// configured or the connection fails it logs and returns, leaving
// LavalinkClient nil so the bot keeps using the legacy player. Must be called
// after the Discord session is open (it needs the bot's user ID).
func (b *Bot) setupLavalink() {
	address := os.Getenv("LAVALINK_ADDRESS")
	if address == "" {
		log.Println("LAVALINK_ADDRESS not set; Lavalink disabled, using legacy player")
		return
	}

	client := disgolink.New(snowflake.MustParse(b.s.State.User.ID),
		disgolink.WithListenerFunc(b.onTrackStart),
		disgolink.WithListenerFunc(b.onTrackEnd),
		disgolink.WithListenerFunc(b.onTrackException),
		disgolink.WithListenerFunc(b.onTrackStuck),
		disgolink.WithListenerFunc(b.onVoiceClosed),
	)

	password := os.Getenv("LAVALINK_PASSWORD")
	if password == "" {
		password = "youshallnotpass"
	}
	secure, _ := strconv.ParseBool(os.Getenv("LAVALINK_SECURE"))

	// Retry the initial connection so we tolerate Lavalink still booting when
	// both containers start together under docker-compose. A cold start that
	// downloads plugins (e.g. LavaSrc) can take a couple of minutes — well past
	// the container being "up" — so keep trying for a few minutes before falling
	// back to the legacy player.
	connected := false
	deadline := time.Now().Add(3 * time.Minute)
	for attempt := 1; ; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, err := client.AddNode(ctx, disgolink.NodeConfig{
			Name:     "main",
			Address:  address,
			Password: password,
			Secure:   secure,
		})
		cancel()
		if err == nil {
			connected = true
			break
		}
		log.Printf("Lavalink connection attempt %d failed: %v", attempt, err)
		client.RemoveNode("main")
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(3 * time.Second)
	}
	if !connected {
		log.Println("could not connect to Lavalink node after 3m; using legacy player")
		return
	}

	// Forward Discord voice gateway updates to Lavalink so it can establish the
	// voice connection on our behalf.
	b.s.AddHandler(b.onVoiceStateUpdate)
	b.s.AddHandler(b.onVoiceServerUpdate)

	LavalinkClient = client
	log.Println("Lavalink connected at", address)

	// An ungraceful prior shutdown (SIGKILL) can leave the bot ghosted into a
	// voice channel; the next play then binds to that stale session and is
	// silent. Once the guild voice states have arrived, leave any channel we're
	// "in" without an active player — that can only be such a ghost.
	go func() {
		time.Sleep(5 * time.Second)
		me := b.s.State.User.ID
		for _, g := range b.s.State.Guilds {
			vs, err := b.s.State.VoiceState(g.ID, me)
			if err != nil || vs == nil || vs.ChannelID == "" {
				continue
			}
			if LavalinkClient.ExistingPlayer(snowflake.MustParse(g.ID)) != nil {
				continue // a real play created a player — not a ghost
			}
			log.Printf("clearing stale voice state in guild %s", g.ID)
			_ = b.s.ChannelVoiceJoinManual(g.ID, "", false, false)
		}
	}()
}

// onVoiceStateUpdate forwards our own voice state changes to Lavalink and drops
// the queue when we leave a channel.
func (b *Bot) onVoiceStateUpdate(s *discordgo.Session, event *discordgo.VoiceStateUpdate) {
	if event.UserID != s.State.User.ID {
		return
	}

	var channelID *snowflake.ID
	if event.ChannelID != "" {
		id := snowflake.MustParse(event.ChannelID)
		channelID = &id
	}
	log.Printf("[voice] own voice state in guild %s: channel=%q", event.GuildID, event.ChannelID)
	LavalinkClient.OnVoiceStateUpdate(context.TODO(), snowflake.MustParse(event.GuildID), channelID, event.SessionID)

	if event.ChannelID == "" {
		// Dropped the voice link (stop / skip-to-empty / kicked): clear the
		// queue but KEEP the announce channel, so a later play still posts its
		// "now playing" there. A full teardown (/unlisten, auto-leave) clears
		// the announce channel itself via leaveVoice.
		LavalinkQueues.Delete(event.GuildID)
	}
}

// onVoiceServerUpdate forwards Discord voice server updates to Lavalink.
func (b *Bot) onVoiceServerUpdate(s *discordgo.Session, event *discordgo.VoiceServerUpdate) {
	log.Printf("[voice] voice server update in guild %s: endpoint=%s", event.GuildID, event.Endpoint)
	LavalinkClient.OnVoiceServerUpdate(context.TODO(), snowflake.MustParse(event.GuildID), event.Token, event.Endpoint)
	if ch, ok := voiceHandshakes.LoadAndDelete(event.GuildID); ok {
		close(ch.(chan struct{}))
	}
}

// onVoiceClosed logs Lavalink losing its voice connection to Discord — a silent
// failure otherwise (no track exception; playback just goes quiet).
func (b *Bot) onVoiceClosed(player disgolink.Player, event lavalink.WebSocketClosedEvent) {
	log.Printf("[voice] Lavalink voice connection closed in guild %s: code=%d reason=%q byRemote=%v",
		event.GuildID(), event.Code, event.Reason, event.ByRemote)
}

var (
	// voiceHandshakes holds, per guild, a channel closed when Discord sends the voice
	// server update for a join warmVoice is waiting on.
	voiceHandshakes sync.Map // guildID -> chan struct{}
	// voiceWarmed marks guilds whose voice link warmVoice already cycled since this
	// process started.
	voiceWarmed sync.Map // guildID -> bool
)

// warmVoice cycles the voice link once per guild after the bot starts: join, wait
// for Discord's voice handshake, leave, so the real join that follows starts clean.
// Right after a restart the first join otherwise plays silently — no errors — until
// the user stops and replays (Discord still holds voice state from the previous
// run); this does that stop-and-replay automatically, once. Must run before the
// play path creates its player or fills the queue: the leave tears both down.
// ponytail: costs ~2 s on the first song per server after a restart.
func (b *Bot) warmVoice(guildID, channelID string) {
	if _, done := voiceWarmed.LoadOrStore(guildID, true); done {
		return
	}
	if LavalinkClient.ExistingPlayer(snowflake.MustParse(guildID)) != nil {
		return // already connected through Lavalink in this run — nothing stale
	}
	handshake := make(chan struct{})
	voiceHandshakes.Store(guildID, handshake)
	if err := b.s.ChannelVoiceJoinManual(guildID, channelID, false, true); err != nil {
		voiceHandshakes.Delete(guildID)
		return
	}
	select {
	case <-handshake:
	case <-time.After(3 * time.Second): // no handshake at all: Discord thought we were already in
		voiceHandshakes.Delete(guildID)
	}
	_ = b.s.ChannelVoiceJoinManual(guildID, "", false, false)
	time.Sleep(1500 * time.Millisecond) // let the leave land before the real join
	log.Printf("[voice] cycled the voice link in guild %s (first play since startup)", guildID)
}

// nowPlayingMsg formats a "now playing" line, appending a masked "Video link"
// hyperlink to the track's URL when Lavalink provides one.
func nowPlayingMsg(t lavalink.Track) string {
	msg := "▶️ Playing: `" + t.Info.Title + "`"
	if t.Info.URI != nil && *t.Info.URI != "" {
		msg += "\n[Video link](" + *t.Info.URI + ")"
	}
	return msg
}

// Custom IDs of the interactive controls on now-playing messages and the
// deep-search picker.
const (
	skipButtonID    = "np_skip"
	repeatButtonID  = "np_repeat"
	pauseButtonID   = "np_pause"
	restartButtonID = "np_restart"
	stopButtonID    = "np_stop"
	queueButtonID   = "np_queue"
	panelButtonID   = "np_panel"
	pickMenuID      = "np_pick"
)

// maxFileBytes caps the size of an uploaded file we'll try to play; larger ones
// are rejected with a message instead of failing silently. Matches Discord's
// default (non-boost) upload limit.
const maxFileBytes = 10 << 20 // 10 MB

// repeatStore maps a short token to a track's replay info, used by the Repeat
// button when the track's URI is too long to embed in a Discord custom ID (100
// char cap) — e.g. uploaded files, whose signed CDN URLs are long. Tokens are
// process-local, so buttons on old messages stop working after a restart.
var (
	repeatStore   sync.Map // token(string) -> repeatTrack
	repeatCounter atomic.Uint64
)

type repeatTrack struct {
	identifier  string // what to load to replay the track (its URI/URL)
	displayName string // title override for the replay's now-playing ("" = none)
}

// trackURI returns a track's URI, or "" when it has none.
func trackURI(t lavalink.Track) string {
	if t.Info.URI != nil {
		return *t.Info.URI
	}
	return ""
}

// nowPlayingComponents returns the interactive controls attached to a
// now-playing message: Skip and Repeat. The Repeat button carries the track's
// URI so it can replay the song when clicked after playback has finished.
func nowPlayingComponents(t lavalink.Track) []discordgo.MessageComponent {
	// Repeat/Restart need to know which track their message is about: embed the
	// URI in the custom ID when it fits the 100-char cap (measured against the
	// longest prefix), else stash it under a short token.
	payload := ""
	if uri := trackURI(t); uri != "" {
		if len(restartButtonID)+1+len(uri) <= 100 {
			payload = ":" + uri // short URI (YouTube etc.): embed directly, stateless
		} else {
			// Long URI (e.g. an uploaded file's signed CDN URL): stash it under a
			// short token so the button stays within Discord's 100-char cap.
			tok := strconv.FormatUint(repeatCounter.Add(1), 36)
			repeatStore.Store(tok, repeatTrack{identifier: uri, displayName: t.Info.Title})
			payload = ":#" + tok
		}
	}
	btn := func(label, id string) discordgo.Button {
		return discordgo.Button{Label: label, Style: discordgo.SecondaryButton, CustomID: id}
	}
	return []discordgo.MessageComponent{
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			btn("Pause ⏸️", pauseButtonID),
			btn("Skip ⏭️", skipButtonID),
			btn("Repeat 🔁", repeatButtonID+payload),
		}},
		discordgo.ActionsRow{Components: []discordgo.MessageComponent{
			btn("Restart ⏮️", restartButtonID+payload),
			btn("Stop ⏹️", stopButtonID),
			btn("Queue 📋", queueButtonID),
			btn("Panel 🎛️", panelButtonID),
		}},
	}
}

// announceChannelFor returns where to post now-playing/status for a guild: the
// channel a recent /play set, else an auto-detected "bot channel" for the guild
// (so Repeat after a restart, or a webhook play, still lands somewhere sensible).
func (b *Bot) announceChannelFor(guildID string) string {
	if mc := musicChannel(guildID); mc != "" {
		return mc // explicit /set-music-channel wins
	}
	if ch, ok := announceChannels.Load(guildID); ok {
		if id, _ := ch.(string); id != "" {
			return id
		}
	}
	return b.defaultAnnounceChannel(guildID)
}

// defaultAnnounceChannel guesses a guild's bot channel when none was assigned:
// a channel whose name looks bot/music-related, else the system channel, else the
// first text channel the bot can post in. Best-effort — returns "" if it finds none.
func (b *Bot) defaultAnnounceChannel(guildID string) string {
	g, err := b.s.State.Guild(guildID)
	if err != nil || g == nil {
		return ""
	}
	botID := b.s.State.User.ID
	canSend := func(ch *discordgo.Channel) bool {
		perms, err := b.s.State.UserChannelPermissions(botID, ch.ID)
		if err != nil {
			return true // can't compute perms (no member cache) — let the send try
		}
		return perms&discordgo.PermissionViewChannel != 0 && perms&discordgo.PermissionSendMessages != 0
	}
	keywords := []string{"bot", "music", "команд", "cmd", "муз", "бот", "spam", "спам", "song", "othershit"}
	var systemCh, firstText string
	for _, ch := range g.Channels {
		if ch.Type != discordgo.ChannelTypeGuildText || !canSend(ch) {
			continue
		}
		name := strings.ToLower(ch.Name)
		for _, kw := range keywords {
			if strings.Contains(name, kw) {
				return ch.ID
			}
		}
		if ch.ID == g.SystemChannelID {
			systemCh = ch.ID
		}
		if firstText == "" {
			firstText = ch.ID
		}
	}
	if systemCh != "" {
		return systemCh
	}
	return firstText
}

// sendNowPlaying posts the now-playing message — with a Skip button — to the
// guild's announce channel (assigned, or the auto-detected bot channel).
func (b *Bot) sendNowPlaying(guildID string, t lavalink.Track) {
	chID := b.announceChannelFor(guildID)
	if chID == "" {
		return
	}
	_, _ = b.s.ChannelMessageSendComplex(chID, &discordgo.MessageSend{
		Content:    nowPlayingMsg(t),
		Components: nowPlayingComponents(t),
	})
}

// interactionResponseLaunchActivity (LAUNCH_ACTIVITY) answers a click by opening
// the app's Activity; the discordgo fork doesn't define it.
const interactionResponseLaunchActivity discordgo.InteractionResponseType = 12

// isRESTCode reports whether err is a Discord API error with the given JSON code.
func isRESTCode(err error, code int) bool {
	var re *discordgo.RESTError
	return errors.As(err, &re) && re.Message != nil && re.Message.Code == code
}

// onComponent routes message-component interactions: the now-playing buttons
// and the deep-search picker. Most handlers just ack the click; pause and the
// picker instead respond by editing the clicked message, so they self-ack.
func (b *Bot) onComponent(s *discordgo.Session, i *discordgo.InteractionCreate) {
	customID := i.MessageComponentData().CustomID
	name, payload, _ := strings.Cut(customID, ":")

	// The /filter-config removal menu is independent of music playback.
	if name == filterRemoveID {
		b.onFilterRemove(s, i)
		return
	}

	// The Panel button opens the web panel as a Discord Activity. It works without
	// Lavalink, so it comes before that check. Discord refuses the launch if
	// Activities aren't turned on for this bot's app (e.g. the staging bot).
	if name == panelButtonID {
		err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{Type: interactionResponseLaunchActivity})
		if err != nil {
			log.Println("launch activity:", err)
			_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
				Type: discordgo.InteractionResponseChannelMessageWithSource,
				Data: &discordgo.InteractionResponseData{Content: "Не получилось открыть панель: у этого бота не включены Activities.", Flags: discordgo.MessageFlagsEphemeral},
			})
		}
		return
	}

	ack := func() {
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseDeferredMessageUpdate,
		})
	}

	if LavalinkClient == nil {
		ack()
		return
	}

	switch name {
	case skipButtonID:
		ack()
		if err := b.SkipLavalink(i.GuildID); err != nil {
			b.ephemeralFollowup(s, i, "Сейчас нечего пропускать.")
		}
	case repeatButtonID:
		ack()
		b.onRepeatButton(s, i, payload)
	case restartButtonID:
		ack()
		b.onRestartButton(s, i, payload)
	case stopButtonID:
		ack()
		if err := b.StopLavalink(i.GuildID); err != nil {
			b.ephemeralFollowup(s, i, "Не получилось остановить: "+err.Error())
		} else {
			b.ephemeralFollowup(s, i, "⏹️ Остановлено")
		}
	case queueButtonID:
		ack()
		b.ephemeralFollowup(s, i, queueText(i.GuildID))
	case pauseButtonID:
		b.onPauseButton(s, i)
	case pickMenuID:
		b.onPickMenu(s, i, payload)
	default:
		ack()
	}
}

// resolveRepeatPayload turns a Repeat/Restart button payload — a track URI, or
// "#token" into repeatStore for long URIs — into a playable identifier plus an
// optional display-name override (uploaded files keep their filename).
func resolveRepeatPayload(payload string) (identifier, displayName string) {
	if tok, isToken := strings.CutPrefix(payload, "#"); isToken {
		if v, found := repeatStore.Load(tok); found {
			rt := v.(repeatTrack)
			return rt.identifier, rt.displayName
		}
		return "", ""
	}
	return payload, ""
}

// onRepeatButton handles the now-playing Repeat button. If the song this button
// belongs to is the one currently playing, it toggles single-track repeat.
// Otherwise (a different song is playing, or playback has finished) it plays the
// button's song now — or queues it behind whatever is currently playing.
func (b *Bot) onRepeatButton(s *discordgo.Session, i *discordgo.InteractionCreate, payload string) {
	identifier, displayName := resolveRepeatPayload(payload)

	// Toggle repeat only when THIS button's song is the current track.
	if identifier != "" && identifier == b.currentTrackURI(i.GuildID) {
		if b.ToggleRepeat(i.GuildID) {
			b.ephemeralFollowup(s, i, "🔁 Повтор текущего трека включён")
		} else {
			b.ephemeralFollowup(s, i, "🔁 Повтор выключен")
		}
		return
	}

	if identifier == "" {
		b.ephemeralFollowup(s, i, "Нечего повторить.")
		return
	}
	// Not the current track: play it now if idle, or queue it behind what's
	// playing (loadAndPlay decides). Report the result back to the clicker only.
	// Prefer the bot's / the clicker's channel in THIS server; if the clicker isn't
	// in voice here, follow them to whatever other server they're connected in.
	guildID := i.GuildID
	ch := b.botVoiceChannel(i.GuildID)
	if ch == "" {
		if vs, err := s.State.VoiceState(i.GuildID, i.Member.User.ID); err == nil && vs != nil {
			ch = vs.ChannelID
		}
	}
	if ch == "" {
		if g, c, found := b.findUserVoice(i.Member.User.ID, i.GuildID); found {
			guildID, ch = g, c
		}
	}
	if ch == "" {
		b.ephemeralFollowup(s, i, "Зайдите в голосовой канал (в этом или другом сервере), чтобы повторить.")
		return
	}
	if guildID != i.GuildID {
		announceChannels.Store(guildID, ch) // panel to the target voice channel's text chat
	}
	go b.loadAndPlay(guildID, ch, identifier, displayName, memberRequester(i.Member), func(m string) { b.ephemeralFollowup(s, i, m) })
}

// onRestartButton seeks the current track back to 0:00 — only when the clicked
// message's track is the one actually playing.
func (b *Bot) onRestartButton(s *discordgo.Session, i *discordgo.InteractionCreate, payload string) {
	identifier, _ := resolveRepeatPayload(payload)
	if identifier == "" || identifier != b.currentTrackURI(i.GuildID) {
		b.ephemeralFollowup(s, i, "Этот трек сейчас не играет.")
		return
	}
	player := LavalinkClient.ExistingPlayer(snowflake.MustParse(i.GuildID))
	if player == nil {
		b.ephemeralFollowup(s, i, "Сейчас ничего не играет.")
		return
	}
	if err := player.Update(context.TODO(), lavalink.WithPosition(0)); err != nil {
		b.ephemeralFollowup(s, i, "Не получилось перемотать: "+err.Error())
		return
	}
	b.ephemeralFollowup(s, i, "⏮️ Сначала")
}

// onPauseButton toggles pause and flips the clicked message's button label
// between "Pause ⏸️" and "Resume ▶️" via an in-place message update.
func (b *Bot) onPauseButton(s *discordgo.Session, i *discordgo.InteractionCreate) {
	ack := func() {
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseDeferredMessageUpdate,
		})
	}
	player := LavalinkClient.ExistingPlayer(snowflake.MustParse(i.GuildID))
	if player == nil || player.Track() == nil {
		ack()
		b.ephemeralFollowup(s, i, "Сейчас ничего не играет.")
		return
	}
	paused := !player.Paused()
	if err := player.Update(context.TODO(), lavalink.WithPaused(paused)); err != nil {
		ack()
		b.ephemeralFollowup(s, i, "Не получилось: "+err.Error())
		return
	}
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Content:    i.Message.Content,
			Components: flipPauseLabel(i.Message.Components, paused),
		},
	}); err != nil {
		log.Println("error updating pause button:", err)
	}
}

// flipPauseLabel returns the message's components with the pause button's label
// reflecting the new paused state. Components from a received message are
// pointers, so mutating in place is safe here.
func flipPauseLabel(components []discordgo.MessageComponent, paused bool) []discordgo.MessageComponent {
	label := "Pause ⏸️"
	if paused {
		label = "Resume ▶️"
	}
	for _, c := range components {
		row, ok := c.(*discordgo.ActionsRow)
		if !ok {
			continue
		}
		for _, rc := range row.Components {
			if btn, ok := rc.(*discordgo.Button); ok && btn.CustomID == pauseButtonID {
				btn.Label = label
			}
		}
	}
	return components
}

// queueText renders the guild's queue, shared by /queue and the Queue button.
func queueText(guildID string) string {
	tracks := LavalinkQueues.Get(guildID).List()
	if len(tracks) == 0 {
		return "Queue is empty"
	}
	out := "Current queue:\n"
	for idx, track := range tracks {
		uri := ""
		if track.Info.URI != nil {
			uri = *track.Info.URI
		}
		out += fmt.Sprintf("%d: [%s](%s)\n", idx+1, track.Info.Title, uri)
	}
	return out
}

// pickSession holds one deep-search's results while the requester chooses.
type pickSession struct {
	tracks         []lavalink.Track
	guildID        string // guild to play in (may differ from where /play was used)
	voiceChannelID string
}

var searchPicks sync.Map // token(string) -> pickSession

// deepSearch handles /play with deep:true — instead of auto-playing the first
// hit, it shows the requester an ephemeral dropdown of the top-10 results.
// Searches the raw query (no "песня lyrics" bias): the user picks manually.
func (b *Bot) deepSearch(s *discordgo.Session, i *discordgo.InteractionCreate, guildID, query, voiceChannelID string) {
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
		Data: &discordgo.InteractionResponseData{Flags: discordgo.MessageFlagsEphemeral},
	}); err != nil {
		log.Println("error deferring deep search:", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	results, err := searchTracks(ctx, query)
	if err != nil {
		editInteraction(s, i, "Error while looking up query: `"+err.Error()+"`")
		return
	}
	if len(results) == 0 {
		editInteraction(s, i, "Nothing found for: `"+query+"`")
		return
	}
	if len(results) > 10 {
		results = results[:10]
	}

	tok := strconv.FormatUint(repeatCounter.Add(1), 36)
	searchPicks.Store(tok, pickSession{tracks: results, guildID: guildID, voiceChannelID: voiceChannelID})

	opts := make([]discordgo.SelectMenuOption, len(results))
	for idx, t := range results {
		opts[idx] = discordgo.SelectMenuOption{
			Label:       truncate(fmt.Sprintf("%d. %s", idx+1, t.Info.Title), 100),
			Value:       strconv.Itoa(idx),
			Description: truncate(t.Info.Author+" · "+fmtDuration(t.Info.Length), 100),
		}
	}
	content := fmt.Sprintf("🔎 Топ-%d по запросу `%s`:", len(results), query)
	comps := []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		discordgo.SelectMenu{
			MenuType:    discordgo.StringSelectMenu,
			CustomID:    pickMenuID + ":" + tok,
			Placeholder: "Выбери трек",
			Options:     opts,
		},
	}}}
	if _, err := s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Content:    &content,
		Components: &comps,
	}); err != nil {
		log.Println("error sending deep-search menu:", err)
	}
}

// onPickMenu handles a deep-search dropdown selection: replaces the picker with
// a confirmation and plays or queues the chosen track.
func (b *Bot) onPickMenu(s *discordgo.Session, i *discordgo.InteractionCreate, token string) {
	expired := func() {
		_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseUpdateMessage,
			Data: &discordgo.InteractionResponseData{
				Content:    "Выбор устарел — запусти `/play` с deep ещё раз.",
				Components: []discordgo.MessageComponent{},
			},
		})
	}

	v, found := searchPicks.LoadAndDelete(token)
	values := i.MessageComponentData().Values
	if !found || len(values) == 0 {
		expired()
		return
	}
	ps := v.(pickSession)
	idx, err := strconv.Atoi(values[0])
	if err != nil || idx < 0 || idx >= len(ps.tracks) {
		expired()
		return
	}
	track := ps.tracks[idx]

	_ = s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Content:    "✅ Выбрано: `" + track.Info.Title + "`",
			Components: []discordgo.MessageComponent{},
		},
	})

	announceID := ""
	if ch, ok := announceChannels.Load(ps.guildID); ok {
		announceID, _ = ch.(string)
	}
	report := func(m string) {
		if announceID != "" {
			_, _ = b.s.ChannelMessageSend(announceID, m)
		}
	}
	go b.startOrQueue(ps.guildID, ps.voiceChannelID, track, memberRequester(i.Member), report)
}

// startOrQueue plays an already-resolved track immediately (joining voice) when
// nothing is playing, or appends it to the queue otherwise.
func (b *Bot) startOrQueue(guildID, voiceChannelID string, track lavalink.Track, by requester, report func(string)) {
	track = tagged(track, by)
	b.warmVoice(guildID, voiceChannelID)
	player := GetOrCreatePlayer(guildID)
	if player == nil {
		report("Music is not available right now.")
		return
	}
	if player.Track() != nil {
		LavalinkQueues.Get(guildID).Add(track)
		report("Добавил в очередь: `" + track.Info.Title + "`")
		return
	}
	if err := b.s.ChannelVoiceJoinManual(guildID, voiceChannelID, false, true); err != nil {
		report("Error joining voice channel: " + err.Error())
		return
	}
	if err := player.Update(context.TODO(), lavalink.WithTrack(track)); err != nil {
		report("Error playing track: " + err.Error())
		return
	}
	b.sendNowPlaying(guildID, track)
}

// truncate caps a string at max runes (Discord limits labels to 100).
func truncate(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max-1]) + "…"
}

// fmtDuration renders a track length as m:ss.
func fmtDuration(d lavalink.Duration) string {
	return fmt.Sprintf("%d:%02d", d.Minutes(), d.SecondsPart())
}

// currentTrackURI returns the URI of the track the guild's player is currently
// playing, or "" if nothing is playing or the track has no URI.
func (b *Bot) currentTrackURI(guildID string) string {
	p := LavalinkClient.ExistingPlayer(snowflake.MustParse(guildID))
	if p == nil {
		return ""
	}
	t := p.Track()
	if t == nil {
		return ""
	}
	return trackURI(*t)
}

// ephemeralFollowup sends a follow-up message visible only to the user who
// clicked the button.
func (b *Bot) ephemeralFollowup(s *discordgo.Session, i *discordgo.InteractionCreate, msg string) {
	_, _ = s.FollowupMessageCreate(i.Interaction, true, &discordgo.WebhookParams{
		Content: msg,
		Flags:   discordgo.MessageFlagsEphemeral,
	})
}

// ToggleRepeat flips single-track repeat for a guild and returns whether repeat
// is now on.
func (b *Bot) ToggleRepeat(guildID string) bool {
	queue := LavalinkQueues.Get(guildID)
	if queue.Type == QueueTypeRepeatTrack {
		queue.Type = QueueTypeNormal
		return false
	}
	queue.Type = QueueTypeRepeatTrack
	return true
}

// SetRepeat sets the guild's repeat mode outright (the web panel's 3-way button).
func (b *Bot) SetRepeat(guildID string, mode QueueType) {
	LavalinkQueues.Get(guildID).Type = mode
}

// maxConsecutiveFails caps how many failing tracks the queue auto-skips in a row
// before it stops, so a systemic problem doesn't blast through the whole queue with
// error spam. A clean finish resets the counter.
const maxConsecutiveFails = 3

// minPlayForSuccess is how long a track must have played before a fault at its end
// counts as a successful play rather than a failure. Discord-CDN MP3 uploads (the
// http source) routinely throw a tail-end FAULT (reason=loadFailed) instead of
// finishing cleanly; without this, repeat never loops them and one such upload
// looks "stuck". A track that dies in under this window is a real failure.
const minPlayForSuccess = 3 * time.Second

// maxStreamRetries caps quiet retries of a track whose stream URL got a 403. YouTube
// rejects a random share of fresh stream URLs (a rejected URL stays rejected), and the
// source re-extracts a new URL on every play, so a retry can succeed. Kept small: once
// they're used up the track falls back to SoundCloud, which beats 20 s of silence.
// Each retry restarts the track, so Lavalink's stuck timer never fires mid-retry.
const maxStreamRetries = 2

// onTrackStart timestamps the current track so onTrackEnd can tell a real load
// failure (dies immediately) from a track that played through and only faulted at
// the very end.
func (b *Bot) onTrackStart(player disgolink.Player, event lavalink.TrackStartEvent) {
	queue := LavalinkQueues.Get(event.GuildID().String())
	queue.markStarted()
	queue.noteStarted(event.Track)
}

// onTrackEnd advances the queue: past a track that finished, and past one that
// failed to play (so a single bad track in a playlist doesn't stall the rest).
func (b *Bot) onTrackEnd(player disgolink.Player, event lavalink.TrackEndEvent) {
	// Stopped / replaced / cleanup are deliberate — never auto-advance those.
	if !event.Reason.MayStartNext() {
		return
	}

	guildID := event.GuildID().String()
	queue := LavalinkQueues.Get(guildID)

	// A stream 403 queued a retry in onTrackException: replay the same track (LavaSrc
	// re-extracts a fresh URL) from where it stopped, instead of skipping it.
	if pos, ok := queue.pendingRetry(); ok {
		queue.clearStarted()
		err := player.Update(context.TODO(), lavalink.WithTrack(event.Track), lavalink.WithPosition(pos))
		if err == nil {
			return
		}
		log.Println("failed to retry track:", err)
	}
	fallback, haveFallback := queue.takeFallback()
	queue.resetRetry()

	// Treat "played for a while then faulted at the end" as a success, so repeat
	// loops it and it doesn't count against the failure cap.
	succeeded := event.Reason == lavalink.TrackEndReasonFinished || queue.playedAtLeast(minPlayForSuccess)
	queue.clearStarted()

	// Skip failed tracks, but give up after too many in a row.
	if fails := queue.noteResult(succeeded); !succeeded && fails > maxConsecutiveFails {
		log.Printf("onTrackEnd: %d consecutive failures in guild %s — not advancing", fails, guildID)
		if haveFallback {
			b.announce(guildID, fallback.failMsg) // onTrackException held it back for the fallback
		}
		return
	}

	// YouTube wouldn't play it: look for the same song on SoundCloud instead of
	// skipping. Off this goroutine, since it does a search.
	if !succeeded && haveFallback {
		go b.playFallback(player, guildID, fallback)
		return
	}

	// Repeat a track that played (cleanly finished, or faulted only at its end).
	if succeeded {
		if queue.Type == QueueTypeRepeatTrack {
			if err := player.Update(context.TODO(), lavalink.WithTrack(event.Track)); err != nil {
				log.Println("failed to repeat track:", err)
			}
			return
		}
		if queue.Type == QueueTypeRepeatQueue {
			queue.Add(event.Track)
		}
	}

	b.playNext(player, guildID)
}

// playNext pulls the next queued track, starts it, and announces it. Returns
// false when the queue is empty. Shared by the track-end and stuck handlers.
func (b *Bot) playNext(player disgolink.Player, guildID string) bool {
	next, ok := LavalinkQueues.Get(guildID).Next()
	if !ok {
		return false
	}
	if err := player.Update(context.TODO(), lavalink.WithTrack(next)); err != nil {
		log.Println("failed to play next track:", err)
		return false
	}
	b.sendNowPlaying(guildID, next)
	return true
}

func (b *Bot) onTrackException(player disgolink.Player, event lavalink.TrackExceptionEvent) {
	guildID := event.GuildID().String()
	// Log the cause explicitly — Exception's %v only prints "severity: message"
	// (the generic "Something broke…"), hiding the actual reason.
	log.Printf("track exception in guild %s: %q [%s] cause=%q", guildID, event.Track.Info.Title, event.Exception.Severity, event.Exception.Cause)
	// A failure here is often a stale/missing poToken (e.g. Lavalink restarted
	// without one). Kick a rate-limited refresh so playback self-heals.
	b.refreshPoTokenOnDemand()
	queue := LavalinkQueues.Get(guildID)
	// A stream 403 is usually just this URL: retry quietly (onTrackEnd replays it with
	// a fresh extraction) and only tell the channel once the retries are used up.
	if strings.Contains(event.Exception.Cause, "403") && queue.takeRetry(event.Track.Info.Identifier, event.Track.Info.Position) {
		log.Printf("retrying %q after a stream 403 (from %s)", event.Track.Info.Title, event.Track.Info.Position)
		return
	}
	// A track that already played through and only faulted at the very end is
	// benign — onTrackEnd loops/advances it — so don't alarm the channel.
	if queue.playedAtLeast(minPlayForSuccess) {
		return
	}
	msg := describeTrackException(event.Track, event.Exception)
	// Don't drop the song: queue a SoundCloud search for it, which onTrackEnd runs.
	// playFallback reports to the channel, so stay quiet here.
	if canFallback(event.Track.Info.SourceName) {
		if q := fallbackQuery(event.Track.Info); q != "" {
			queue.setFallback(trackFallback{query: q, failMsg: msg})
			return
		}
	}
	b.announce(guildID, msg)
}

// announce posts a status message to the guild's music/announce channel, if any.
func (b *Bot) announce(guildID, msg string) {
	if chID := b.announceChannelFor(guildID); chID != "" {
		_, _ = b.s.ChannelMessageSend(chID, msg)
	}
}

// canFallback reports whether a failed track is worth looking for on SoundCloud:
// not one that's already from SoundCloud, and not an uploaded file (its "title" is
// just a filename).
func canFallback(source string) bool {
	return source != "soundcloud" && source != "http" && source != "local"
}

var (
	// bracketsRe strips "(Lyrics)", "[Official Video]", "【MV】" and the like.
	bracketsRe = regexp.MustCompile(`\s*[(\[{【][^)\]}】]*[)\]}】]`)
	// channelNoiseRe strips YouTube channel suffixes that aren't part of the artist.
	channelNoiseRe = regexp.MustCompile(`(?i)\s*(vevo|- topic|official)$`)
)

// fallbackQuery builds a SoundCloud search for the same song. YouTube titles usually
// name the artist already ("Artist - Song (Lyrics)"), so strip the bracketed noise and
// search the title; otherwise prefix the artist (Spotify mirrors) or channel name.
func fallbackQuery(info lavalink.TrackInfo) string {
	title := strings.TrimSpace(bracketsRe.ReplaceAllString(info.Title, ""))
	if title == "" {
		title = strings.TrimSpace(info.Title)
	}
	if title == "" || strings.Contains(title, " - ") {
		return title
	}
	if author := strings.TrimSpace(channelNoiseRe.ReplaceAllString(info.Author, "")); author != "" {
		return author + " " + title
	}
	return title
}

// playFallback plays the first SoundCloud hit for a song YouTube wouldn't stream, so
// music keeps going while YouTube refuses this server. If SoundCloud has nothing
// either, it reports the original error and moves on to the next queued track.
func (b *Bot) playFallback(player disgolink.Player, guildID string, fb trackFallback) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var hit *lavalink.Track
	first := func(ts []lavalink.Track) {
		if len(ts) > 0 {
			hit = &ts[0]
		}
	}
	LavalinkClient.BestNode().LoadTracksHandler(ctx, lavalink.SearchTypeSoundCloud.Apply(fb.query), disgolink.NewResultHandler(
		func(t lavalink.Track) { hit = &t },
		func(p lavalink.Playlist) { first(p.Tracks) },
		first,
		func() {},
		func(err error) { log.Println("soundcloud fallback search:", err) },
	))

	// The user stopped, skipped or started something else while we searched.
	if player.ChannelID() == nil || player.Track() != nil {
		return
	}
	if hit == nil {
		b.announce(guildID, fb.failMsg+"\nНа SoundCloud тоже не нашёл — пропускаю.")
		b.playNext(player, guildID)
		return
	}
	if err := player.Update(context.TODO(), lavalink.WithTrack(*hit)); err != nil {
		log.Println("soundcloud fallback play:", err)
		b.playNext(player, guildID)
		return
	}
	log.Printf("soundcloud fallback in guild %s: %q -> %q", guildID, fb.query, hit.Info.Title)
	b.announce(guildID, "⚠️ YouTube не отдал трек — играю версию с SoundCloud.")
	b.sendNowPlaying(guildID, *hit)
}

// describeTrackException turns a Lavalink playback exception into a clear,
// user-facing message: the track, what likely went wrong, and what to do. The raw
// cause is appended (spoilered) for debugging.
func describeTrackException(track lavalink.Track, exc lavalink.Exception) string {
	title := track.Info.Title
	if title == "" {
		title = "трек"
	}
	msg := "⚠️ Не смог воспроизвести «" + title + "»\n" + adviceForException(exc)
	if cause := strings.TrimSpace(exc.Cause); cause != "" {
		if r := []rune(cause); len(r) > 300 { // rune-safe truncate (cause may be UTF-8)
			cause = string(r[:300]) + "…"
		}
		msg += "\nПричина: ||" + cause + "||"
	}
	return msg
}

// adviceForException maps a playback exception to a human explanation + fix. It
// keys off the underlying cause first (the specific reason), then falls back to
// the Lavalink severity:
//   - common     → the source rejected the track (removed/private/geo/age); pick another.
//   - suspicious → the source misbehaved (e.g. YouTube changed something); retry, maybe update.
//   - fault      → something broke internally/network-side; retry, else it's a bot/infra issue.
func adviceForException(exc lavalink.Exception) string {
	c := strings.ToLower(exc.Cause + " " + exc.Message)
	switch {
	// First: the same cause lists every client's error, and the others often read "unavailable" or "sign in".
	case containsAny(c, "remote cipher"):
		return "🔐 Сломалась расшифровка YouTube (yt-cipher) — YouTube обновил плеер. На сервере: `docker compose pull yt-cipher && docker compose up -d yt-cipher`."
	case containsAny(c, "not available", "unavailable", "removed", "private", "does not exist", "terminated", "no longer"):
		return "🚫 Видео недоступно (удалено, приватное или заблокировано). Попробуй другую ссылку или поиск."
	case containsAny(c, "confirm your age", "sign in to confirm", "age-restricted", "inappropriate", "log in", "sign in"):
		return "🔞 Возрастное ограничение — нужен вход через аккаунт (cookies). Попробуй другой источник."
	case containsAny(c, "not available in your", "region", "country", "geo"):
		return "🌍 Недоступно в этом регионе. Попробуй другой трек."
	case containsAny(c, "429", "too many requests", "rate limit", "rate-limit"):
		return "⏳ Слишком много запросов к источнику. Подожди минуту и попробуй снова."
	case containsAny(c, "403", "forbidden", "access denied"):
		return "⛔ Источник отклонил запрос (403). Обычно временно — попробуй ещё раз через минуту. Если повторяется — на сервере пора обновить yt-cipher и плагин youtube-source."
	case containsAny(c, "timed out", "timeout", "read timed out", "connection reset", "unexpected end", "premature", "connection"):
		return "📡 Поток оборвался или таймаут. Попробуй ещё раз — часто помогает."
	case containsAny(c, "copyright", "blocked it", "who has blocked"):
		return "©️ Заблокировано правообладателем. Попробуй другую версию."
	case containsAny(c, "no playable", "no supported", "no formats", "requires login", "sabr", "could not find", "failed to load", "extract", "yt-dlp"):
		return "🧩 Не удалось получить аудио-поток (проблема извлечения). Попробуй другой трек; если у всех — на сервере пора обновить yt-cipher и плагин youtube-source."
	}
	switch exc.Severity {
	case lavalink.SeverityCommon:
		return "🚫 Трек нельзя воспроизвести (проблема на стороне источника). Попробуй другой."
	case lavalink.SeveritySuspicious:
		return "⚠️ Источник повёл себя странно (возможно, YouTube что-то поменял). Попробуй ещё раз; если повторяется — нужно обновление бота."
	default: // fault
		return "💥 Внутренняя ошибка воспроизведения. Попробуй ещё раз; если повторяется — проблема на стороне бота/сервера."
	}
}

// containsAny reports whether s contains any of subs.
func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// onTrackStuck fires when a stream stalls (more common with SoundCloud's HLS than
// YouTube). Lavalink does not end the track itself, so skip to the next one —
// honoring the same consecutive-failure cap as onTrackEnd — instead of sitting
// silent.
func (b *Bot) onTrackStuck(player disgolink.Player, event lavalink.TrackStuckEvent) {
	guildID := event.GuildID().String()
	log.Printf("track stuck in guild %s (threshold %s) — skipping", guildID, event.Threshold)
	queue := LavalinkQueues.Get(guildID)
	queue.clearStarted()
	if fails := queue.noteResult(false); fails > maxConsecutiveFails {
		log.Printf("onTrackStuck: %d consecutive failures in guild %s — not advancing", fails, guildID)
		return
	}
	b.playNext(player, guildID)
}

// GetOrCreatePlayer returns the Lavalink player for a guild, creating one if it
// does not exist yet. Returns nil when Lavalink is disabled.
func GetOrCreatePlayer(guildID string) disgolink.Player {
	if LavalinkClient == nil {
		return nil
	}
	return LavalinkClient.Player(snowflake.MustParse(guildID))
}

// StopLavalink clears the queue, stops playback and disconnects from voice.
func (b *Bot) StopLavalink(guildID string) error {
	LavalinkQueues.Get(guildID).Clear()
	if player := LavalinkClient.ExistingPlayer(snowflake.MustParse(guildID)); player != nil {
		if err := player.Update(context.TODO(), lavalink.WithNullTrack()); err != nil {
			return err
		}
	}
	// Leaving the channel ("" channel ID) tears down the Lavalink voice link.
	return b.s.ChannelVoiceJoinManual(guildID, "", false, false)
}

// PauseLavalink pauses or resumes the guild's player.
func (b *Bot) PauseLavalink(guildID string, paused bool) error {
	player := LavalinkClient.ExistingPlayer(snowflake.MustParse(guildID))
	if player == nil {
		return errors.New("no active player")
	}
	return player.Update(context.TODO(), lavalink.WithPaused(paused))
}

// SkipLavalink jumps to the next queued track, or stops if the queue is empty.
func (b *Bot) SkipLavalink(guildID string) error {
	player := LavalinkClient.ExistingPlayer(snowflake.MustParse(guildID))
	if player == nil {
		return errors.New("no active player")
	}
	queue := LavalinkQueues.Get(guildID)
	if cur := player.Track(); cur != nil && queue.Type == QueueTypeRepeatQueue {
		queue.Add(*cur) // a skipped song stays in the loop, like one that finished
	}
	next, ok := queue.Next()
	if !ok {
		return player.Update(context.TODO(), lavalink.WithNullTrack())
	}
	if err := player.Update(context.TODO(), lavalink.WithTrack(next)); err != nil {
		return err
	}
	b.sendNowPlaying(guildID, next)
	return nil
}

// findUserVoice locates a voice channel the user is connected to: the preferred
// guild first (where the command was used), then any other guild the bot shares
// with them — first match wins, no disambiguation. Relies on cached voice states
// (TrackVoice + the GuildVoiceStates intent, both already on).
func (b *Bot) findUserVoice(userID, preferGuildID string) (guildID, channelID string, ok bool) {
	if preferGuildID != "" {
		if vs, err := b.s.State.VoiceState(preferGuildID, userID); err == nil && vs != nil && vs.ChannelID != "" {
			return preferGuildID, vs.ChannelID, true
		}
	}
	for _, g := range b.s.State.Guilds {
		if g.ID == preferGuildID {
			continue
		}
		if vs, err := b.s.State.VoiceState(g.ID, userID); err == nil && vs != nil && vs.ChannelID != "" {
			return g.ID, vs.ChannelID, true
		}
	}
	return "", "", false
}

// onPlay handles the /play command: it loads the requested
// track/playlist/search through the node and plays (or queues) it.
func (b *Bot) onPlay(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if LavalinkClient == nil {
		respond(s, i, "Music is not available right now.")
		return
	}

	identifier, displayName, rawQuery, deep, ok := b.resolveIdentifier(s, i)
	if !ok {
		return
	}

	// Join wherever the user actually is: this server first, then any other server
	// the bot shares with them.
	guildID, voiceChannel, ok := b.findUserVoice(i.Member.User.ID, i.GuildID)
	if !ok {
		respond(s, i, "You need to be in a voice channel! (в этом или другом сервере с ботом)")
		return
	}

	// The now-playing panel and its buttons must live in the guild we actually play
	// in, or the buttons would target the wrong player. Same guild: the channel you
	// used; cross-guild: the target voice channel's own text chat.
	announceCh := i.ChannelID
	if guildID != i.GuildID {
		announceCh = voiceChannel
	}
	announceChannels.Store(guildID, announceCh)

	// deep:true on a text query → let the user pick from the top-10 instead of
	// auto-playing the first hit.
	if deep && rawQuery != "" {
		b.deepSearch(s, i, guildID, rawQuery, voiceChannel)
		return
	}

	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
	}); err != nil {
		log.Println("error deferring interaction:", err)
		return
	}

	b.playWithFallback(guildID, voiceChannel, identifier, displayName, rawQuery, memberRequester(i.Member), func(m string) {
		editInteraction(s, i, m)
	})
}

// playWithFallback plays identifier and, when a Cyrillic free-text query found
// nothing, retries once with the query transliterated to Latin — spoken English
// titles come out of the Russian STT as Cyrillic phonetics.
func (b *Bot) playWithFallback(guildID, voiceChannelID, identifier, displayName, rawQuery string, by requester, report func(string)) (res playResult) {
	play := func(id string) (notFound bool) {
		res = b.loadAndPlay(guildID, voiceChannelID, id, displayName, by, report)
		return res.Status == "notfound"
	}
	if !play(identifier) {
		return
	}
	// A free-text search YouTube Music had nothing for: plain YouTube also has
	// non-music videos. Keyed on the identifier, not rawQuery, which also holds
	// typed URLs (a dead link mustn't turn into a search for the URL text).
	if strings.HasPrefix(identifier, string(lavalink.SearchTypeYouTubeMusic)+":") &&
		!play(lavalink.SearchTypeYouTube.Apply(rawQuery+searchSuffix)) {
		return
	}
	if rawQuery == "" || !hasCyrillic(rawQuery) {
		return
	}
	latin := anglicize(rawQuery)
	report("🔎 Пробую латиницей: `" + latin + "`")
	if !play(lavalink.SearchTypeYouTubeMusic.Apply(latin)) {
		return
	}
	play(lavalink.SearchTypeYouTube.Apply(latin + searchSuffix))
	return
}

// loadAndPlay resolves an identifier on the Lavalink node and either starts it
// (if nothing is playing) or queues it. Status goes through the report callback
// so the slash command (interaction edit) and the voice command (channel
// message) share this core. Caller must have checked LavalinkClient != nil.
func (b *Bot) loadAndPlay(guildID, voiceChannelID, identifier, displayName string, by requester, report func(string)) (res playResult) {
	b.warmVoice(guildID, voiceChannelID)
	player := GetOrCreatePlayer(guildID)
	queue := LavalinkQueues.Get(guildID)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var toPlay *lavalink.Track
	queued := func(tracks ...lavalink.Track) {
		for i := range tracks {
			tracks[i] = tagged(tracks[i], by)
		}
		queue.Add(tracks...)
		res.Position = len(queue.List())
	}
	LavalinkClient.BestNode().LoadTracksHandler(ctx, identifier, disgolink.NewResultHandler(
		func(track lavalink.Track) {
			if displayName != "" {
				track.Info.Title = displayName // uploaded files: show the filename
			}
			report("Loaded: `" + track.Info.Title + "`")
			res = playResult{Status: "queued", Title: track.Info.Title}
			if player.Track() == nil {
				toPlay = &track
			} else {
				queued(track)
			}
		},
		func(playlist lavalink.Playlist) {
			report(fmt.Sprintf("Loaded playlist `%s` with %d tracks", playlist.Info.Name, len(playlist.Tracks)))
			res = playResult{Status: "playlist", Playlist: playlist.Info.Name, Count: len(playlist.Tracks)}
			if player.Track() == nil && len(playlist.Tracks) > 0 {
				toPlay = &playlist.Tracks[0]
				queued(playlist.Tracks[1:]...)
			} else {
				queued(playlist.Tracks...)
			}
		},
		func(tracks []lavalink.Track) {
			report("Loaded: `" + tracks[0].Info.Title + "`")
			res = playResult{Status: "queued", Title: tracks[0].Info.Title}
			if player.Track() == nil {
				toPlay = &tracks[0]
			} else {
				queued(tracks[0])
			}
		},
		func() {
			report("Nothing found for: `" + identifier + "`")
			res = playResult{Status: "notfound"}
		},
		func(err error) {
			report("Error while looking up query: `" + err.Error() + "`")
			res = playResult{Status: "error", Error: err.Error()}
		},
	))

	if toPlay == nil {
		// Nothing found, or the track was queued behind the current one.
		return
	}
	track := tagged(*toPlay, by)

	if err := b.s.ChannelVoiceJoinManual(guildID, voiceChannelID, false, true); err != nil {
		report("Error joining voice channel: " + err.Error())
		return playResult{Status: "error", Error: err.Error()}
	}

	if err := player.Update(context.TODO(), lavalink.WithTrack(track)); err != nil {
		report("Error playing track: " + err.Error())
		return playResult{Status: "error", Error: err.Error()}
	}

	b.sendNowPlaying(guildID, track)
	if res.Status == "queued" {
		res = playResult{Status: "playing", Title: track.Info.Title}
	}
	return
}

// playQuery is the non-interaction entry point used by voice commands: resolve
// the spoken query and play it in voiceChannelID (the channel the ears bot is
// listening in). Status messages go to announceChannelID (may be empty).
func (b *Bot) playQuery(guildID, voiceChannelID, query, announceChannelID string, by requester) playResult {
	report := func(m string) {
		if announceChannelID != "" {
			_, _ = b.s.ChannelMessageSend(announceChannelID, m)
		}
	}

	if LavalinkClient == nil {
		report("Music is not available right now.")
		return playResult{Status: "error", Error: "music unavailable"}
	}
	if voiceChannelID == "" {
		report("You need to be in a voice channel!")
		return playResult{Status: "error", Error: "no voice channel"}
	}

	identifier, err := queryToIdentifier(query)
	if err != nil {
		report("Something went wrong: " + err.Error())
		return playResult{Status: "error", Error: err.Error()}
	}

	return b.playWithFallback(guildID, voiceChannelID, identifier, "", query, by, report)
}

// resolveIdentifier turns the /play options (a query string or an uploaded
// file) into a Lavalink identifier. It reports false (after responding to the
// user) when no usable input was given.
func (b *Bot) resolveIdentifier(s *discordgo.Session, i *discordgo.InteractionCreate) (identifier, displayName, rawQuery string, deep, ok bool) {
	data := i.ApplicationCommandData()

	var query string
	var file *discordgo.MessageAttachment
	for _, opt := range data.Options {
		switch opt.Name {
		case "query":
			query = opt.StringValue()
		case "deep":
			deep = opt.BoolValue()
		case "file":
			if id, ok := opt.Value.(string); ok {
				if f, ok := data.Resolved.Attachments[id]; ok {
					file = f
				}
			}
		}
	}

	switch {
	case query != "":
		id, err := queryToIdentifier(query)
		if err != nil {
			respond(s, i, "Something went wrong: "+err.Error())
			return "", "", "", false, false
		}
		return id, "", query, deep, true
	case file != nil:
		if file.Size > maxFileBytes {
			respond(s, i, fmt.Sprintf("Файл слишком большой: %d МБ (максимум %d МБ).", file.Size>>20, maxFileBytes>>20))
			return "", "", "", false, false
		}
		return file.URL, file.Filename, "", false, true
	default:
		respond(s, i, "No music data given")
		return "", "", "", false, false
	}
}

// searchSuffix is appended to plain-YouTube fallback searches to bias them toward
// the actual track (a lyrics / official-audio upload) over covers, live takes,
// reactions, etc. YouTube Music searches don't need it — they return the song.
const searchSuffix = " lyrics"

// queryToIdentifier turns a raw query (typed or spoken) into a Lavalink
// identifier: URLs (YouTube, Spotify, SoundCloud, Deezer, ...) and explicit
// "xxsearch:" prefixes pass straight through — Lavalink resolves them via the
// youtube / LavaSrc / native SoundCloud sources — while plain text becomes a
// YouTube Music search: it returns the actual song, and it's the YouTube search
// that works on this server's IP (plain ytsearch comes back empty).
// playWithFallback retries plain YouTube when YouTube Music has nothing.
func queryToIdentifier(query string) (string, error) {
	if urlPattern.MatchString(query) || searchPattern.MatchString(query) {
		return query, nil
	}
	return lavalink.SearchTypeYouTubeMusic.Apply(query), nil
}

// searchTracks searches YouTube Music, then plain YouTube for anything YT Music
// doesn't carry (non-music videos). Shared by the deep-search picker and the web
// panel; the error is only returned if no search found anything.
func searchTracks(ctx context.Context, query string) ([]lavalink.Track, error) {
	node := LavalinkClient.BestNode()
	if node == nil {
		return nil, errors.New("no Lavalink node available")
	}
	var lastErr error
	for _, st := range []lavalink.SearchType{lavalink.SearchTypeYouTubeMusic, lavalink.SearchTypeYouTube} {
		var results []lavalink.Track
		node.LoadTracksHandler(ctx, st.Apply(query), disgolink.NewResultHandler(
			func(t lavalink.Track) { results = []lavalink.Track{t} },
			func(p lavalink.Playlist) { results = p.Tracks },
			func(ts []lavalink.Track) { results = ts },
			func() {},
			func(err error) { lastErr = err },
		))
		if len(results) > 0 {
			return results, nil
		}
	}
	return nil, lastErr
}
