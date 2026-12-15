package bot

import (
	"fmt"
	"log"
	"math/rand/v2"
	"time"

	"github.com/bwmarrin/discordgo"
)

func (b *Bot) onStop(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if LavalinkClient == nil {
		respond(s, i, "Music is not available right now.")
		return
	}
	if err := b.StopLavalink(i.GuildID); err != nil {
		respond(s, i, "Error stopping: "+err.Error())
		return
	}
	respond(s, i, "Stopped track!")
}

func (b *Bot) onPause(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if LavalinkClient == nil {
		respond(s, i, "Music is not available right now.")
		return
	}
	paused := !GetOrCreatePlayer(i.GuildID).Paused()
	if err := b.PauseLavalink(i.GuildID, paused); err != nil {
		respond(s, i, "Error: "+err.Error())
		return
	}
	if paused {
		respond(s, i, "Paused!")
	} else {
		respond(s, i, "Continued!")
	}
}

func (b *Bot) onRepeat(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if LavalinkClient == nil {
		respond(s, i, "Music is not available right now.")
		return
	}
	if b.ToggleRepeat(i.GuildID) {
		respond(s, i, "Repeating currently playing track!")
	} else {
		respond(s, i, "Stopped repeating!")
	}
}

func (b *Bot) onSkip(s *discordgo.Session, i *discordgo.InteractionCreate) {
	if LavalinkClient == nil {
		respond(s, i, "Music is not available right now.")
		return
	}
	if err := b.SkipLavalink(i.GuildID); err != nil {
		respond(s, i, "Error skipping: "+err.Error())
		return
	}
	respond(s, i, "Skipped!")
}

// wakeupPace spaces the moves evenly. Discord lets a bot move members 10 times per
// 10 s (X-RateLimit headers, measured 2026-12-15); asking faster just bursts 10
// moves and then stalls for the rest of the window.
const wakeupPace = time.Second

// wakeUp drags the target through every other voice channel 15–30 times over, one
// move per wakeupPace (each move plays Discord's move sound), then back to the
// channel they started in.
func (b *Bot) wakeUp(s *discordgo.Session, i *discordgo.InteractionCreate) {
	target := i.ApplicationCommandData().Options[0].UserValue(s)
	vs, err := s.State.VoiceState(i.GuildID, target.ID)
	if err != nil || vs.ChannelID == "" {
		respond(s, i, target.Mention()+" is not in a voice channel.")
		return
	}
	origin := vs.ChannelID
	g, err := s.State.Guild(i.GuildID)
	if err != nil {
		respond(s, i, "Error: "+err.Error())
		return
	}
	var hops []string
	s.State.RLock()
	for _, c := range g.Channels {
		if c.ID != origin && (c.Type == discordgo.ChannelTypeGuildVoice || c.Type == discordgo.ChannelTypeGuildStageVoice) {
			hops = append(hops, c.ID)
		}
	}
	s.State.RUnlock()

	respond(s, i, "Waking up "+target.Mention()+"...")
	start := time.Now()
	var path []string
	for range 15 + rand.IntN(16) { // 15–30 laps through the other channels
		path = append(path, hops...)
	}
	moves, outcome := rotate(s, i.GuildID, target.ID, origin, path, wakeupPace)
	took := time.Since(start).Round(100 * time.Millisecond)
	switch outcome {
	case "left":
		editInteraction(s, i, fmt.Sprintf("%s left voice after %d moves, so they're awake.", target.Mention(), moves))
	case "woke":
		editInteraction(s, i, fmt.Sprintf("%s toggled mute/deafen after %d moves (%s), so they're awake; moved them back.", target.Mention(), moves, took))
	default:
		editInteraction(s, i, fmt.Sprintf("Done: %d moves in %s.", moves, took))
	}
}

// rotate moves the user through path, one move per pace, then back to origin.
// Before each move it checks the user: gone from voice means "left" (stop, don't
// pull them back in); a changed self-mute or self-deafen means "woke" (move them
// straight back to origin and stop). Otherwise the outcome is "done".
func rotate(s *discordgo.Session, guildID, userID, origin string, path []string, pace time.Duration) (moves int, outcome string) {
	vs, err := s.State.VoiceState(guildID, userID)
	if err != nil {
		return 0, "left"
	}
	mute, deaf := vs.SelfMute, vs.SelfDeaf
	tick := time.NewTicker(pace)
	defer tick.Stop()
	for n, ch := range append(path, origin) {
		if n > 0 {
			<-tick.C
		}
		vs, err := s.State.VoiceState(guildID, userID)
		if err != nil || vs.ChannelID == "" {
			return moves, "left"
		}
		woke := vs.SelfMute != mute || vs.SelfDeaf != deaf
		if woke {
			ch = origin
		}
		err = s.GuildMemberMove(guildID, userID, &ch)
		if isRESTCode(err, discordgo.ErrCodeTargetIsNotConnectedToVoice) {
			return moves, "left"
		}
		if err != nil {
			log.Printf("[wakeup] couldn't move %s to %s: %v", userID, ch, err)
		} else {
			moves++
		}
		if woke {
			return moves, "woke"
		}
	}
	return moves, "done"
}

func editInteraction(s *discordgo.Session, i *discordgo.InteractionCreate, msg string) {
	s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Content: &msg,
	})
}
