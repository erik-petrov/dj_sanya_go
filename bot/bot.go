package bot

import (
	"encoding/json"
	"log"
	"time"

	"github.com/bwmarrin/discordgo"
)

type Bot struct {
	s         *discordgo.Session
	ears      *discordgo.Session // second session used only to receive voice
	guildID   string
	earsToken string
	ytToken   string
	sfToken   string
	sfSecret  string
}

type Boot struct {
	GuildID   string
	Token     string
	EarsToken string
	YtToken   string
	SfToken   string
	SfSecret  string
}

func New(boot Boot) (*Bot, error) {
	s, err := discordgo.New("Bot " + boot.Token)
	if err != nil {
		return nil, err
	}
	// Lavalink needs the voice state/server gateway events and a cached voice
	// state so we can find which channel the requesting user is in.
	s.Identify.Intents |= discordgo.IntentsGuildVoiceStates
	// The play-hook and the message filter read message text, which needs the
	// privileged Message Content intent (plus Guild Messages). Only request them
	// when one is enabled — asking for a privileged intent that isn't enabled in
	// the Developer Portal makes the gateway reject our login.
	if hookEnabled() || filterEnabled() {
		s.Identify.Intents |= discordgo.IntentsGuildMessages | discordgo.IntentMessageContent
	}
	s.State.TrackVoice = true
	return &Bot{s: s, guildID: boot.GuildID, earsToken: boot.EarsToken, ytToken: boot.YtToken, sfToken: boot.SfToken, sfSecret: boot.SfSecret}, nil
}

func (b *Bot) Start() error {
	loadBans()
	loadMusicChannels()
	if err := openGateway(b.s); err != nil {
		return err
	}
	b.setupLavalink()
	b.setupPoToken()
	b.setupEars()
	go watchGateway(b.s, b.ears)
	b.setupCommands()
	b.setupHook()
	b.setupWeb()
	b.setupKick()
	b.setupFilter()
	return nil
}

const (
	// gatewayWedgedAfter is how long a session's lock may stay taken. A healthy
	// session holds it for moments, a connection attempt for under a minute.
	gatewayWedgedAfter = 2 * time.Minute
	// gatewayDeadAfter is how long a session may go without a heartbeat ACK while
	// its lock is free, i.e. while discordgo is still retrying by itself.
	gatewayDeadAfter = 10 * time.Minute
)

// openGateway is s.Open() that can't hang: the first login can hit the deadlock
// described at watchGateway too, before that watchdog is running.
func openGateway(s *discordgo.Session) error {
	t := time.AfterFunc(gatewayWedgedAfter, func() {
		log.Fatal("gateway login has been deadlocked for ", gatewayWedgedAfter, ", exiting so Docker restarts the bot")
	})
	defer t.Stop()
	return s.Open()
}

// watchGateway exits the process, so Docker restarts the bot, once a gateway
// session is beyond saving. discordgo wedges a session for good when Discord
// answers a resume with Op 9 Invalid Session, which can follow any reconnect:
// onEvent's CloseWithCode waits on the session lock Open() is holding, and the
// bot sits offline without logging anything. Unfixed upstream as of v0.29, and
// that lock never frees, so a restart is the only way out. Nil sessions (ears
// disabled) are skipped.
func watchGateway(sessions ...*discordgo.Session) {
	health := make([]gatewayHealth, len(sessions))
	for i := range health {
		health[i] = gatewayHealth{lockFree: time.Now(), ack: time.Now()}
	}
	for range time.Tick(15 * time.Second) {
		for i, s := range sessions {
			if s == nil {
				continue
			}
			if problem := health[i].check(s, time.Now()); problem != "" {
				log.Fatalf("gateway session %d %s, exiting so Docker restarts the bot", i, problem)
			}
		}
	}
}

// gatewayHealth is when a session's lock was last seen free, and its last known
// heartbeat ACK.
type gatewayHealth struct{ lockFree, ack time.Time }

// check returns what is wrong with the session, or "" while it may still recover.
// It must never block on the session lock: a wedged session holds it forever.
func (h *gatewayHealth) check(s *discordgo.Session, now time.Time) string {
	if s.TryRLock() {
		h.lockFree, h.ack = now, s.LastHeartbeatAck
		s.RUnlock()
	}
	if d := now.Sub(h.lockFree); d > gatewayWedgedAfter {
		return "has been deadlocked for " + d.Round(time.Second).String()
	}
	if d := now.Sub(h.ack); d > gatewayDeadAfter {
		return "got no heartbeat ACK for " + d.Round(time.Second).String()
	}
	return ""
}

func (b *Bot) Close() {
	if b.ears != nil {
		if err := b.ears.Close(); err != nil {
			log.Println("Error closing ears session:", err)
		}
	}
	err := b.s.Close()
	if err != nil {
		log.Println("Error closing Discord session:", err)
		return
	}
}

// GetUsersInVoice returns how many users are currently in the given voice channel.
func (b *Bot) GetUsersInVoice(chn *discordgo.Channel) int {
	if chn == nil {
		return -1
	}
	gd, err := b.s.State.Guild(chn.GuildID)
	if err != nil {
		log.Println(err)
		return -1
	}
	amount := 0
	for _, h := range gd.VoiceStates {
		if h.ChannelID == chn.ID {
			amount++
		}
	}
	return amount
}

func (b *Bot) debug(s *discordgo.Session, i *discordgo.InteractionCreate) {
	ch, _ := b.s.Channel(i.ChannelID)
	log.Println(b.GetUsersInVoice(ch))
}

func (b *Bot) queue(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if LavalinkClient == nil {
		respond(s, i, "Music is not available right now.")
		return
	}

	respond(s, i, queueText(i.GuildID))
}

func (b *Bot) setupCommands() {
	commands := []*discordgo.ApplicationCommand{
		{
			Name:        "pause",
			Description: "Pauses currently playing music",
		},
		{
			Name:        "repeat",
			Description: "Repeats the currently playing track.",
		},
		{
			Name:        "stop",
			Description: "Stops the bot from playing.",
		},
		{
			Name:        "play",
			Description: "Plays music.",
			Options: []*discordgo.ApplicationCommandOption{

				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "query",
					Description: "music name/yt link",
					Required:    false,
				},
				{
					Type:        discordgo.ApplicationCommandOptionAttachment,
					Name:        "file",
					Description: "music file",
					Required:    false,
				},
				{
					Type:        discordgo.ApplicationCommandOptionBoolean,
					Name:        "deep",
					Description: "choose the track from the top-10 search results",
					Required:    false,
				},
			},
		},
		{
			Name:        "skip",
			Description: "Skips the currently playing song for a next one",
		},
		{
			Name:        "seek",
			Description: "Seek within the current track: 1:23, 90, +30, -15",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "time",
					Description: "Position (1:23 / 90) or offset (+30 / -15)",
					Required:    true,
				},
			},
		},
		{
			Name:        "wakeup",
			Description: "Drags the user through every other voice channel and back.",
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionUser,
					Name:        "user",
					Description: "User to wake up",
					Required:    true,
				},
			},
		},
		{
			Name:        "debug",
			Description: "whatever i need to debug rn",
		},
		{
			Name:        "queue",
			Description: "Current queue",
		},
		{
			Name:        "listen",
			Description: "Make the bot join your voice channel and listen for voice commands.",
		},
		{
			Name:        "unlisten",
			Description: "Stop listening and leave the voice channel.",
		},
		{
			Name:                     "ban",
			Description:              "Ban a user from using the bot (owner only).",
			DefaultMemberPermissions: &adminOnlyPerm,
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionUser,
					Name:        "user",
					Description: "User to ban",
					Required:    false,
				},
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "id",
					Description: "User ID to ban (for someone not in the server)",
					Required:    false,
				},
			},
		},
		{
			Name:                     "unban",
			Description:              "Unban a user (owner only).",
			DefaultMemberPermissions: &adminOnlyPerm,
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionUser,
					Name:        "user",
					Description: "User to unban",
					Required:    false,
				},
				{
					Type:        discordgo.ApplicationCommandOptionString,
					Name:        "id",
					Description: "User ID to unban (for someone not in the server)",
					Required:    false,
				},
			},
		},
		{
			Name:                     "set-music-channel",
			Description:              "Set where now-playing and status messages are posted.",
			DefaultMemberPermissions: &manageMessagesPerm,
			Options: []*discordgo.ApplicationCommandOption{
				{
					Type:        discordgo.ApplicationCommandOptionChannel,
					Name:        "channel",
					Description: "Music / announce channel",
					Required:    true,
				},
			},
		},
	}

	commandHandlers := map[string]func(s *discordgo.Session, i *discordgo.InteractionCreate){
		"stop": b.onStop,

		"repeat": b.onRepeat,

		"pause": b.onPause,

		"play": b.onPlay,

		"skip": b.onSkip,

		"seek": b.onSeek,

		"wakeup": b.wakeUp,

		"debug": b.debug,

		"queue": b.queue,

		"listen": b.onListen,

		"unlisten": b.onUnlisten,

		"ban": b.onBan,

		"unban": b.onUnban,

		"set-music-channel": b.onSetMusicChannel,
	}

	b.s.AddHandler(func(s *discordgo.Session, i *discordgo.InteractionCreate) {
		// Banned users can't use anything — commands or buttons.
		if uid := interactionUserID(i); uid != "" && isBanned(uid) {
			denyBanned(s, i)
			return
		}
		// Block everything unless the bot itself has Administrator on this server.
		if !botHasAdmin(i) {
			denyBotNoAdmin(s, i)
			return
		}
		switch i.Type {
		case discordgo.InteractionApplicationCommand:
			if h, ok := commandHandlers[i.ApplicationCommandData().Name]; ok {
				h(s, i)
			}
		case discordgo.InteractionMessageComponent:
			b.onComponent(s, i)
		}
	})

	b.s.AddHandler(func(s *discordgo.Session, r *discordgo.Ready) {
		log.Printf("Logged in as: %v#%v", s.State.User.Username, s.State.User.Discriminator)
	})

	// Leave voice automatically once no humans remain in the bot's channel.
	b.s.AddHandler(b.onUserVoiceUpdate)

	if b.guildID == "" {
		log.Println("registering global slash commands (visible in every server; can take up to ~1h to propagate)")
	} else {
		log.Println("registering slash commands to guild", b.guildID)
	}

	// Merge in the message-filter commands when the filter is enabled; the
	// interaction router above shares the same commandHandlers map.
	if filterEnabled() {
		fcmds, fhandlers := b.filterCommands()
		commands = append(commands, fcmds...)
		for name, h := range fhandlers {
			commandHandlers[name] = h
		}
	}

	// Bulk-overwrite registers exactly this set (and prunes any stale commands)
	// in a single call. With an empty guildID it targets the global scope, so
	// the commands show up in every server the bot is in. Non-fatal: a transient
	// failure shouldn't take the whole bot down.
	if err := registerCommands(b.s, b.guildID, commands); err != nil {
		log.Println("failed to register slash commands:", err)
	}
}

// registerCommands bulk-overwrites the app's commands, keeping the Activity's
// "Launch" command (type 4, PRIMARY_ENTRY_POINT) that Discord creates once
// Activities are turned on: leaving it out fails the whole overwrite (error 50240).
// discordgo has no type for it, so it is carried over as raw JSON.
func registerCommands(s *discordgo.Session, guildID string, commands []*discordgo.ApplicationCommand) error {
	endpoint := discordgo.EndpointApplicationGlobalCommands(s.State.User.ID)
	if guildID != "" {
		endpoint = discordgo.EndpointApplicationGuildCommands(s.State.User.ID, guildID)
	}
	all := make([]any, 0, len(commands)+1)
	for _, c := range commands {
		all = append(all, c)
	}
	if guildID == "" { // entry point commands are global only
		body, err := s.RequestWithBucketID("GET", endpoint, nil, endpoint)
		if err != nil {
			return err
		}
		var existing []map[string]any
		if err := json.Unmarshal(body, &existing); err != nil {
			return err
		}
		for _, c := range existing {
			if c["type"] == float64(4) {
				delete(c, "id")
				delete(c, "application_id")
				delete(c, "version")
				all = append(all, c)
			}
		}
	}
	_, err := s.RequestWithBucketID("PUT", endpoint, all, endpoint)
	return err
}
