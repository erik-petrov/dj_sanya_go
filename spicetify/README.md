# Sanya Play — Spicetify extension

Sends a Spotify track to the Sanya Discord bot from the Spotify **desktop** app.
It POSTs the track's `open.spotify.com` URL to the same Discord webhook the
bot watches; the bot resolves it via LavaSrc (Spotify → mirrored to YouTube) and
plays it in whatever voice channel you're currently in.

Requires [Spicetify](https://spicetify.app) and the bot's LavaSrc/Spotify setup
(`SPOTIFY_ID` / `SPOTIFY_SECRET`) to be configured.

There are two builds — use the one matching your Spicetify major version
(`spicetify --version`):

- **v3 (Rust CLI, modular runtime):** the `sanya-play/` folder (a module).
- **v2 (classic):** the single `sanya-play.js` file.

## Install — Spicetify v3 (modular)

v3 replaced `config extensions` with **modules**. A module is a folder under
`Modules/<id>/` in the config dir.

1. Open the config folder:
   ```
   spicetify config open
   ```
2. Copy the whole `sanya-play/` folder into `Modules/` there
   (so you have `Modules\sanya-play\metadata.json` + `index.js`).
3. Apply:
   ```
   spicetify apply
   ```
4. Confirm it's seen: `spicetify pkg list` should list `sanya-play`. If it's not
   loaded, `spicetify restart`.

## Install — Spicetify v2 (classic)

1. Find your Spicetify config dir:
   ```
   spicetify config-dir
   ```
2. Copy `sanya-play.js` into the `Extensions/` folder inside it.
3. Enable and apply:
   ```
   spicetify config extensions sanya-play.js
   spicetify apply
   ```

## Configure

In Spotify: click your profile (top-right) → **Sanya Play settings**, then fill in:

- **Discord webhook URL** — from the bot's control channel (Edit channel →
  Integrations → Webhooks → New Webhook → Copy URL).
- **Password** — the `HOOK_PASSWORD` from the bot's `.env`.
- **Your Discord user ID** — Discord → Settings → Advanced → Developer Mode,
  then right-click yourself → Copy User ID.

## Use

- **Right-click** any track / album / playlist → **Play on Sanya** — sends it.
- To send the **current song**, right-click the now-playing track (bottom-left) →
  **Play on Sanya**.

The v2 build also added a top button, but current Spotify no longer mounts custom
topbar/playbar buttons (they inject into renamed DOM containers), so the v3 module
uses the context menu only — which is the reliable path.

You must be in a voice channel when you trigger it.

## Notes

- Albums/playlists send the whole collection (the bot queues them).
- The **webhook URL + password together** are the credential — keep them private.
- Podcast episodes may not resolve (LavaSrc mirrors music tracks).

## Compatibility

On **Spicetify v2**, a Spotify auto-update regularly breaks this without touching
the file — symptoms are an **empty right-click item**, the **menu closing on
hover**, a `Cannot destructure property 'startMs'` console error, or (when Spotify
runs well ahead of v2) the button and menu item **silently not appearing at all**.
That's Spicetify's shims lagging the Spotify build, not this extension. On v2 the
only fixes are to update Spicetify (`spicetify upgrade`) — and once you're on the
newest stable and it still fails, Spotify has outrun v2, so you must downgrade
Spotify and freeze it, or move to v3.

**Spicetify v3 fixes this for good:** it self-repairs after Spotify updates and
ships a built-in updater block (`spicetify spotify-updates block`). The `sanya-play/`
module above is the v3 build. If the v3 right-click item ever misbehaves, it's a
classmap/runtime issue Spicetify manages centrally — update with
`spicetify self-update` / `spicetify pkg update`, not by editing this module.
