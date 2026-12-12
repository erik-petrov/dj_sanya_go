package bot

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/gorilla/websocket"
)

// TestGatewayWedge replays the sequence that took the bot offline (Op 7 Reconnect,
// then Op 9 Invalid Session in reply to the resume) against a fake gateway, and
// checks the watchdog tells the wedged session from a healthy one. If it fails
// because the session never wedges, discordgo fixed the deadlock: watchGateway's
// lock check can go.
func TestGatewayWedge(t *testing.T) {
	reconnect := make(chan struct{})
	conns := 0
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/"
		if r.URL.Path == "/gateway" {
			fmt.Fprintf(w, `{"url":%q}`, wsURL)
			return
		}
		c, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		send := func(msg string) { _ = c.WriteMessage(websocket.TextMessage, []byte(msg)) }
		conns++
		first := conns == 1
		send(`{"t":null,"s":null,"op":10,"d":{"heartbeat_interval":41250}}`)
		_, _, _ = c.ReadMessage() // identify, then resume on the second connection
		if first {
			send(fmt.Sprintf(`{"t":"READY","s":1,"op":0,"d":{"v":9,"session_id":"x","resume_gateway_url":%q,"user":{"id":"1"},"guilds":[]}}`, wsURL))
			<-reconnect
			send(`{"t":null,"s":null,"op":7,"d":null}`)
		} else {
			send(`{"t":null,"s":null,"op":9,"d":false}`)
		}
		for err == nil {
			_, _, err = c.ReadMessage()
		}
	}))

	old := discordgo.EndpointGateway
	discordgo.EndpointGateway = srv.URL + "/gateway"
	defer func() { discordgo.EndpointGateway = old }()

	s, _ := discordgo.New("Bot x")
	s.LogLevel = -1
	if err := s.Open(); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	h := gatewayHealth{lockFree: start, ack: start}
	if p := h.check(s, start); p != "" {
		t.Fatalf("healthy session reported as: %s", p)
	}
	if p := h.check(s, start.Add(gatewayDeadAfter+time.Minute)); !strings.Contains(p, "heartbeat") {
		t.Fatalf("stale ACK with a free lock: got %q", p)
	}

	close(reconnect)
	time.Sleep(4 * time.Second) // Op 7 close (1 s), reconnect, resume, Op 9
	h = gatewayHealth{lockFree: start, ack: start}
	if p := h.check(s, start.Add(gatewayWedgedAfter-time.Second)); p != "" {
		t.Fatalf("a briefly held lock must not count as wedged: %s", p)
	}
	if p := h.check(s, start.Add(gatewayWedgedAfter+time.Second)); !strings.Contains(p, "deadlocked") {
		t.Fatalf("wedged session not detected: got %q", p)
	}
}
