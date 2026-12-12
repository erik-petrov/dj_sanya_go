# dj_sanya_go

A Discord music bot (Go + [Lavalink](https://lavalink.dev)) with a couple of thin
"remote" clients that let you fire tracks at it from outside Discord. Everything
that talks to the bot from the outside does so through a single Discord **webhook**
— no exposed ports.

## Parts

| Path | What it is |
|------|------------|
| [`bot/`](bot/) | The bot itself: slash commands, voice playback, queue, message filter, play-hook, web panel. |
| [`lavalink/`](lavalink/) | Lavalink image. YouTube plays through the youtube-source plugin (OAuth) with yt-cipher decoding stream signatures; yt-dlp + bgutil are baked in as a rollback. `application.yml` is host-local and **not** in git. |
| [`extension/`](extension/README.md) | Browser extension — send the current **YouTube** video to the bot. |
| [`spicetify/`](spicetify/README.md) | [Spicetify](https://spicetify.app) extension — send the current **Spotify** track from the desktop app. |
| [`stt/`](stt/) | Speech-to-text sidecar for voice commands. |
| `third_party/` | Vendored `discordgo` fork (DAVE E2EE). |

## The webhook contract (what ties the clients to the bot)

Both the browser extension and the Spicetify extension are thin clients. They all
do the same thing — POST this to a Discord webhook in the bot's control channel:

```
{ "content": "<HOOK_PASSWORD> <your discord user id> <track url>" }
```

The bot (`bot/hook.go`) watches that channel, checks the password, finds which
voice channel you're in across all its guilds, plays the URL there, and deletes
the trigger message (the password rides in the text).

**If you change this format, the bot and both clients change together** — which is
exactly why they live in one repo. The password + webhook URL together are the
credential; keep them private and keep the control channel private.

Relevant bot env: `HOOK_PASSWORD` (enables the hook), `HOOK_CHANNEL_ID` (optional —
restrict to one channel).

## Deploy

Server-side (docker-compose):

```bash
git pull && docker compose up -d --build dj_sanya_go
```

Rebuild Lavalink (yt-dlp/deno/sanitizer changes) only when `lavalink/` changed:

```bash
docker compose build lavalink && docker compose up -d --force-recreate lavalink
```

If every YouTube track fails with a "Remote cipher service" error, YouTube changed its player; update yt-cipher:

```bash
docker compose pull yt-cipher && docker compose up -d yt-cipher
```

`lavalink/application.yml` diverges per host and is edited on the server directly —
never blindly synced from a dev machine.

## Clients — quick pointers

- Browser (YouTube): [`extension/README.md`](extension/README.md)
- Spotify (Spicetify): [`spicetify/README.md`](spicetify/README.md)

Both are installed manually (unpacked / copied) and configured in-app with the
webhook URL, password, and your Discord user ID. They're not published to any store.
