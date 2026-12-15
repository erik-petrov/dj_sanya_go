package bot

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
)

// TestRotate checks /wakeup walks the whole path and returns the user to origin,
// stops without pulling them back once they leave voice, and puts them back as soon
// as they toggle deafen.
func TestRotate(t *testing.T) {
	s, _ := discordgo.New("Bot x")
	var got []string
	var after func(n int) // runs after each move the fake Discord accepts
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChannelID string `json:"channel_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		got = append(got, body.ChannelID)
		after(len(got))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	old := discordgo.EndpointGuilds
	discordgo.EndpointGuilds = srv.URL + "/"
	defer func() { discordgo.EndpointGuilds = old }()

	g := &discordgo.Guild{ID: "g"}
	_ = s.State.GuildAdd(g)
	setVoice := func(vs *discordgo.VoiceState) { // what Discord's gateway would tell the bot
		s.State.Lock()
		defer s.State.Unlock()
		g.VoiceStates = nil
		if vs != nil {
			g.VoiceStates = []*discordgo.VoiceState{vs}
		}
	}
	sleeping := &discordgo.VoiceState{GuildID: "g", UserID: "u", ChannelID: "a", SelfMute: true, SelfDeaf: true}
	path := []string{"b", "c", "b", "c"}
	run := func(name string, onMove func(n int), wantOutcome string, want ...string) {
		t.Helper()
		got, after = nil, onMove
		setVoice(sleeping)
		moves, outcome := rotate(s, "g", "u", "a", path, time.Millisecond)
		if outcome != wantOutcome || moves != len(want) || !slices.Equal(got, want) {
			t.Fatalf("%s: outcome=%s moves=%d got=%v, want %s %v", name, outcome, moves, got, wantOutcome, want)
		}
	}

	run("full", func(int) {}, "done", "b", "c", "b", "c", "a")
	run("left", func(n int) {
		if n == 2 {
			setVoice(nil)
		}
	}, "left", "b", "c")
	run("undeafened", func(n int) {
		if n == 2 {
			setVoice(&discordgo.VoiceState{GuildID: "g", UserID: "u", ChannelID: "c"})
		}
	}, "woke", "b", "c", "a")
}
