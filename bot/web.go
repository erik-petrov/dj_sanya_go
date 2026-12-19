package bot

import (
	"crypto/rand"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"

	"github.com/bwmarrin/discordgo"
)

// Web control panel: a Discord-OAuth-gated browser UI over the bot's existing
// controls. Enabled only when WEB_ADDR + WEB_BASE_URL + DISCORD_CLIENT_ID/SECRET
// are set. Sessions are in-memory (lost on restart → re-login). Sits behind an
// HTTPS reverse proxy.
//
// ponytail: in-memory sessions, no DB; polling frontend, no websocket.

// The panel's static files: index.html (the whole app), the Inter font, icons,
// the web manifest, and discord-sdk.js, Discord's Embedded App SDK
// (@discord/embedded-app-sdk 2.5.0) bundled into one file for the Activity mode:
// inside Discord the page may only load scripts through Discord's proxy, so it
// can't come from a CDN. Rebuild it with `esbuild --bundle --format=esm --minify`
// over `export { DiscordSDK } from '@discord/embedded-app-sdk'`.
//
//go:embed web
var webFiles embed.FS

var (
	webBaseURL      string
	webClientID     string
	webClientSecret string
	webSessions     sync.Map // sessionID -> *webSession
)

type webSession struct {
	userID   string
	username string          // display name
	avatar   string          // avatar image URL
	guilds   map[string]bool // guild IDs the user belongs to (from OAuth)
}

func (b *Bot) setupWeb() {
	addr := os.Getenv("WEB_ADDR")
	webBaseURL = strings.TrimRight(os.Getenv("WEB_BASE_URL"), "/")
	webClientID = os.Getenv("DISCORD_CLIENT_ID")
	webClientSecret = os.Getenv("DISCORD_CLIENT_SECRET")
	if addr == "" || webBaseURL == "" || webClientID == "" || webClientSecret == "" {
		log.Println("web panel disabled (need WEB_ADDR, WEB_BASE_URL, DISCORD_CLIENT_ID, DISCORD_CLIENT_SECRET)")
		return
	}

	mux := http.NewServeMux()
	static, _ := fs.Sub(webFiles, "web")
	mux.Handle("/", http.FileServerFS(static))
	mux.HandleFunc("/img", webImage)
	mux.HandleFunc("/login", b.webLogin)
	mux.HandleFunc("/callback", b.webCallback)
	mux.HandleFunc("/logout", b.webLogout)
	mux.HandleFunc("/api/activity/config", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]string{"client_id": webClientID})
	})
	mux.HandleFunc("POST /api/activity/login", b.activityLogin)
	mux.HandleFunc("/api/me", b.webAuth(b.apiMe))
	mux.HandleFunc("/api/state", b.webAuth(b.apiState))
	mux.HandleFunc("/api/play", b.webAuth(b.apiPlay))
	mux.HandleFunc("/api/search", b.webAuth(b.apiSearch))
	mux.HandleFunc("/api/skip", b.webAuth(b.apiSkip))
	mux.HandleFunc("/api/stop", b.webAuth(b.apiStop))
	mux.HandleFunc("/api/pause", b.webAuth(b.apiPause))
	mux.HandleFunc("/api/repeat", b.webAuth(b.apiRepeat))
	mux.HandleFunc("/api/seek", b.webAuth(b.apiSeek))
	mux.HandleFunc("/api/volume", b.webAuth(b.apiVolume))
	mux.HandleFunc("/api/queue/", b.webAuth(b.apiQueueEdit))
	mux.HandleFunc("/api/lyrics", b.webAuth(b.apiLyrics))

	go func() {
		log.Println("web panel listening on", addr)
		if err := http.ListenAndServe(addr, mux); err != nil {
			log.Println("web panel stopped:", err)
		}
	}()
}

// ---- helpers ----

func randID() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// sessionOf finds the caller's session: the cookie on the website, or the
// "Authorization: Bearer <session>" header in the Discord Activity, where the page
// runs in an iframe on discordsays.com and browsers (Safari, the iOS app) drop
// cookies.
func (b *Bot) sessionOf(r *http.Request) *webSession {
	sid, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		c, err := r.Cookie("sanya_session")
		if err != nil {
			return nil
		}
		sid = c.Value
	}
	if v, ok := webSessions.Load(sid); ok {
		return v.(*webSession)
	}
	return nil
}

// webAuth gates an API handler: 401 if not logged in, 403 if banned.
func (b *Bot) webAuth(h func(http.ResponseWriter, *http.Request, *webSession)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess := b.sessionOf(r)
		if sess == nil {
			http.Error(w, "not logged in", http.StatusUnauthorized)
			return
		}
		if isBanned(sess.userID) {
			http.Error(w, "banned", http.StatusForbidden)
			return
		}
		h(w, r, sess)
	}
}

// guildParam returns the ?guild= value, but only if the user is actually in it.
func guildParam(w http.ResponseWriter, r *http.Request, sess *webSession) (string, bool) {
	g := r.URL.Query().Get("guild")
	if g == "" || !sess.guilds[g] {
		http.Error(w, "not your guild", http.StatusForbidden)
		return "", false
	}
	return g, true
}

// webLoginAllowed reports whether a user may sign in to the panel. With
// WEB_OWNERS_ONLY=true (staging) only OWNER_IDS can; otherwise anyone who shares a
// server with the bot. Checked when a session is created, so the website and the
// Activity are both covered.
func webLoginAllowed(userID string) bool {
	return os.Getenv("WEB_OWNERS_ONLY") != "true" || isOwnerID(userID)
}

const ownersOnlyMsg = "This panel is limited to the bot's owners."

// ---- pages ----

func (b *Bot) webLogin(w http.ResponseWriter, r *http.Request) {
	state := randID()
	http.SetCookie(w, &http.Cookie{Name: "oauth_state", Value: state, Path: "/", MaxAge: 300, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	q := url.Values{
		"client_id":     {webClientID},
		"redirect_uri":  {webBaseURL + "/callback"},
		"response_type": {"code"},
		"scope":         {"identify guilds"},
		"state":         {state},
	}
	http.Redirect(w, r, "https://discord.com/oauth2/authorize?"+q.Encode(), http.StatusFound)
}

func (b *Bot) webCallback(w http.ResponseWriter, r *http.Request) {
	c, err := r.Cookie("oauth_state")
	if err != nil || c.Value == "" || c.Value != r.URL.Query().Get("state") {
		http.Error(w, "bad oauth state", http.StatusBadRequest)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		http.Error(w, "no code", http.StatusBadRequest)
		return
	}
	token, err := discordTokenExchange(code, webBaseURL+"/callback")
	if err != nil {
		log.Println("oauth token exchange:", err)
		http.Error(w, "login failed", http.StatusBadGateway)
		return
	}
	user, guilds, err := discordUserAndGuilds(token)
	if err != nil {
		log.Println("oauth fetch user:", err)
		http.Error(w, "login failed", http.StatusBadGateway)
		return
	}
	if !webLoginAllowed(user.ID) {
		http.Redirect(w, r, "/#owners-only", http.StatusFound) // the page explains
		return
	}
	sid := randID()
	webSessions.Store(sid, user.session(guilds))
	http.SetCookie(w, &http.Cookie{Name: "sanya_session", Value: sid, Path: "/", MaxAge: 7 * 24 * 3600, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode})
	http.Redirect(w, r, "/", http.StatusFound)
}

func (b *Bot) webLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie("sanya_session"); err == nil {
		webSessions.Delete(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: "sanya_session", Value: "", Path: "/", MaxAge: -1})
	http.Redirect(w, r, "/", http.StatusFound)
}

// activityLogin finishes sign-in inside the Discord Activity: the page gets a
// code from the SDK's authorize(), we swap it for a token and open a session. The
// token goes back too, because the page must hand it to the SDK's authenticate().
func (b *Bot) activityLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Code string `json:"code"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.Code == "" {
		http.Error(w, "no code", http.StatusBadRequest)
		return
	}
	token, err := discordTokenExchange(in.Code, "") // Activity codes carry no redirect URI
	if err != nil {
		log.Println("activity token exchange:", err)
		http.Error(w, "login failed", http.StatusBadGateway)
		return
	}
	user, guilds, err := discordUserAndGuilds(token)
	if err != nil {
		log.Println("activity fetch user:", err)
		http.Error(w, "login failed", http.StatusBadGateway)
		return
	}
	if !webLoginAllowed(user.ID) {
		http.Error(w, ownersOnlyMsg, http.StatusForbidden)
		return
	}
	sid := randID()
	webSessions.Store(sid, user.session(guilds))
	writeJSON(w, map[string]string{"session": sid, "access_token": token})
}

// ---- Discord OAuth (hand-rolled) ----

type discordUser struct {
	ID         string `json:"id"`
	Username   string `json:"username"`
	GlobalName string `json:"global_name"`
	Avatar     string `json:"avatar"`
}

func (u discordUser) session(guilds map[string]bool) *webSession {
	name := u.GlobalName
	if name == "" {
		name = u.Username
	}
	avatar := (&discordgo.User{ID: u.ID, Avatar: u.Avatar}).AvatarURL("64")
	return &webSession{userID: u.ID, username: name, avatar: avatar, guilds: guilds}
}

func discordTokenExchange(code, redirectURI string) (string, error) {
	form := url.Values{
		"client_id":     {webClientID},
		"client_secret": {webClientSecret},
		"grant_type":    {"authorization_code"},
		"code":          {code},
	}
	if redirectURI != "" {
		form.Set("redirect_uri", redirectURI)
	}
	resp, err := http.PostForm("https://discord.com/api/oauth2/token", form)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("token status %d: %s", resp.StatusCode, body)
	}
	var t struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&t); err != nil {
		return "", err
	}
	return t.AccessToken, nil
}

func discordGet(token, path string, out any) error {
	req, _ := http.NewRequest(http.MethodGet, "https://discord.com/api"+path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: status %d", path, resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

func discordUserAndGuilds(token string) (discordUser, map[string]bool, error) {
	var u discordUser
	if err := discordGet(token, "/users/@me", &u); err != nil {
		return u, nil, err
	}
	var gs []struct {
		ID string `json:"id"`
	}
	if err := discordGet(token, "/users/@me/guilds", &gs); err != nil {
		return u, nil, err
	}
	m := make(map[string]bool, len(gs))
	for _, g := range gs {
		m[g.ID] = true
	}
	return u, m, nil
}
