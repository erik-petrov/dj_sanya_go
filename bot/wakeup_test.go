package bot

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// TestRotate checks /wakeup walks the whole path in order, and stops once the user
// leaves voice instead of dragging them back into the original channel.
func TestRotate(t *testing.T) {
	var got []string
	leaveAfter := 0 // moves allowed before the fake user disconnects; 0 = never
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			ChannelID string `json:"channel_id"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if leaveAfter > 0 && len(got) == leaveAfter {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"message": "Target user is not connected to voice.", "code": 40032}`))
			return
		}
		got = append(got, body.ChannelID)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	old := discordgo.EndpointGuilds
	discordgo.EndpointGuilds = srv.URL + "/"
	defer func() { discordgo.EndpointGuilds = old }()
	s, _ := discordgo.New("Bot x")

	path := []string{"b", "c", "d", "a"}
	if moves, left := rotate(s, "g", "u", path); moves != 4 || left || !slices.Equal(got, path) {
		t.Fatalf("full rotation: moves=%d left=%v got=%v", moves, left, got)
	}

	got, leaveAfter = nil, 2
	if moves, left := rotate(s, "g", "u", path); moves != 2 || !left || !slices.Equal(got, []string{"b", "c"}) {
		t.Fatalf("user left: moves=%d left=%v got=%v", moves, left, got)
	}
}
