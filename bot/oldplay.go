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

// wakeUp hops the target through every other voice channel 15–30 times over, back
// to back (discordgo's rate limiter is the only brake; every hop plays Discord's
// move sound), then returns them to the channel they started in.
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
	moves, left := rotate(s, i.GuildID, target.ID, append(path, origin))
	if left {
		editInteraction(s, i, target.Mention()+" left voice, so they're awake.")
		return
	}
	editInteraction(s, i, fmt.Sprintf("Done: %d moves in %s.", moves, time.Since(start).Round(100*time.Millisecond)))
}

// rotate moves the user through path in order. It stops once they leave voice
// (they woke up), so a later move can't pull them back in.
func rotate(s *discordgo.Session, guildID, userID string, path []string) (moves int, left bool) {
	for _, ch := range path {
		err := s.GuildMemberMove(guildID, userID, &ch)
		if isRESTCode(err, discordgo.ErrCodeTargetIsNotConnectedToVoice) {
			return moves, true
		}
		if err != nil {
			log.Printf("[wakeup] couldn't move %s to %s: %v", userID, ch, err)
			continue
		}
		moves++
	}
	return moves, false
}

func editInteraction(s *discordgo.Session, i *discordgo.InteractionCreate, msg string) {
	s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{
		Content: &msg,
	})
}
