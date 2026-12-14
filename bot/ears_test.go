package bot

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// TestMissingAccess checks /listen can recognize a private channel: the body is what
// Discord really answers when the ears bot asks for a channel it can't see.
func TestMissingAccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"message": "Missing Access", "code": 50001}`))
	}))
	defer srv.Close()
	old := discordgo.EndpointChannels
	discordgo.EndpointChannels = srv.URL + "/"
	defer func() { discordgo.EndpointChannels = old }()

	s, _ := discordgo.New("Bot x")
	_, err := s.Channel("1")
	if !isRESTCode(err, discordgo.ErrCodeMissingAccess) {
		t.Fatalf("not recognized as missing access: %v", err)
	}
	if isRESTCode(err, discordgo.ErrCodeUnknownChannel) || isRESTCode(nil, discordgo.ErrCodeMissingAccess) {
		t.Fatal("other codes and nil must not match")
	}
}
