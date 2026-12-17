package bot

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bwmarrin/discordgo"
)

// TestRegisterKeepsEntryPoint checks the global overwrite carries over the Activity's
// Launch command; without it Discord rejects the whole overwrite (error 50240).
func TestRegisterKeepsEntryPoint(t *testing.T) {
	var put []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			_, _ = io.WriteString(w, `[{"id":"1","application_id":"app","version":"9","name":"play","type":1,"description":"x"},
				{"id":"2","application_id":"app","version":"9","name":"launch","type":4,"handler":2,"description":""}]`)
			return
		}
		_ = json.NewDecoder(r.Body).Decode(&put)
		_, _ = io.WriteString(w, "[]")
	}))
	defer srv.Close()
	old := discordgo.EndpointApplications
	discordgo.EndpointApplications = srv.URL + "/applications"
	defer func() { discordgo.EndpointApplications = old }()

	s, _ := discordgo.New("Bot x")
	s.State.User = &discordgo.User{ID: "app"}
	err := registerCommands(s, "", []*discordgo.ApplicationCommand{{Name: "play", Description: "x"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(put) != 2 || put[0]["name"] != "play" || put[1]["name"] != "launch" || put[1]["handler"] != float64(2) || put[1]["id"] != nil {
		t.Fatalf("overwrite body: %v", put)
	}
}
