// Sanya Play — Spicetify v3 module.
//
// Sends a Spotify track to the Sanya Discord bot (via a Discord webhook), which
// resolves it through LavaSrc and plays it in your current voice channel. This is
// the v3 (modular runtime) build; the classic v2 single-file extension is
// ../sanya-play.js.
//
// Install (v3):
//   1. copy this whole `sanya-play/` folder into the Spicetify Modules folder
//      (`spicetify config open` -> Modules\sanya-play\)
//   2. spicetify apply
// Configure via the profile menu -> "Sanya Play settings".
//
// No topbar/playbar button: both inject into DOM containers that current Spotify
// renamed, so they mount nowhere. The context menu uses the current (React) path
// and works, including the now-playing track's own menu (see menuUri).

const KEYS = {
  webhook: "sanya:webhook",
  password: "sanya:password",
  userid: "sanya:userid",
};

const cfg = () => ({
  webhook: Spicetify.LocalStorage.get(KEYS.webhook) || "",
  password: Spicetify.LocalStorage.get(KEYS.password) || "",
  userid: Spicetify.LocalStorage.get(KEYS.userid) || "",
});

const notify = (msg, isErr) => Spicetify.showNotification(msg, !!isErr);

// spotify:track:ID -> https://open.spotify.com/track/ID (also album/playlist/episode).
function uriToUrl(uri) {
  const m = /^spotify:(track|album|playlist|episode):([a-zA-Z0-9]+)/.exec(uri || "");
  return m ? `https://open.spotify.com/${m[1]}/${m[2]}` : null;
}

// The item a context menu was opened on. Now-playing menus (bottom bar, side panel)
// carry only {canToggleCanvas}, since Spotify reads the track from player state, so
// they have no URI of their own. That's why this uses ContextMenuV2.Item: the older
// ContextMenu.Item only sees URIs in props and hides itself on those menus.
function menuUri(props) {
  if (!props) return undefined;
  if (props.uris) return props.uris.length === 1 ? props.uris[0] : undefined;
  const uri = props.uri ?? props.item?.uri ?? props.reference?.uri;
  return uri ?? ("canToggleCanvas" in props ? Spicetify.Player.data?.item?.uri : undefined);
}

// Spotify's "Context Menu 2.0" layout (remote flag enableContextMenuLayoutV2, which
// Spotify switches on per account) renders menus through a branch Spicetify doesn't
// hook, so no extension items appear in any menu. Keep the classic layout through
// Spotify's own flag-override API (the one behind its debug window): the override
// persists and applies without a reload. Drop this once Spicetify hooks the new layout.
async function keepClassicMenus() {
  const api = Spicetify.Platform?.RemoteConfigDebugAPI;
  const flag = (await api?.getProperties())?.find(
    (p) => p.source === "web" && p.name === "enableContextMenuLayoutV2",
  );
  if (flag && flag.localValue !== false) await api.setOverride({ ref: flag, value: false });
}

async function send(uri) {
  const c = cfg();
  if (!c.webhook || !c.password || !c.userid) {
    notify("Sanya Play: fill in settings first", true);
    openSettings();
    return;
  }
  const url = uriToUrl(uri);
  if (!url) {
    notify("Sanya Play: unsupported item", true);
    return;
  }
  try {
    const res = await fetch(c.webhook, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ content: `${c.password} ${c.userid} ${url}` }),
    });
    if (res.ok) notify("Sent to Sanya \u25B6");
    else notify(`Sanya Play: webhook error ${res.status}`, true);
  } catch (e) {
    notify("Sanya Play: " + e.message, true);
  }
}

// ---- settings modal ----
function openSettings() {
  const c = cfg();
  const wrap = document.createElement("div");
  wrap.style.cssText = "display:flex;flex-direction:column;gap:10px;";

  const field = (labelText, value, type) => {
    const label = document.createElement("label");
    label.style.cssText = "display:flex;flex-direction:column;gap:4px;font-size:13px;";
    label.append(labelText);
    const input = document.createElement("input");
    input.type = type || "text";
    input.value = value || "";
    input.style.cssText =
      "padding:8px;border-radius:4px;border:1px solid #555;background:#121212;color:#fff;";
    label.appendChild(input);
    wrap.appendChild(label);
    return input;
  };

  const wh = field("Discord webhook URL", c.webhook, "url");
  const pw = field("Password", c.password, "password");
  const uid = field("Your Discord user ID", c.userid, "text");

  const save = document.createElement("button");
  save.textContent = "Save";
  save.style.cssText =
    "margin-top:6px;padding:8px;border:0;border-radius:20px;background:#1db954;color:#000;font-weight:700;cursor:pointer;";
  save.onclick = () => {
    Spicetify.LocalStorage.set(KEYS.webhook, wh.value.trim());
    Spicetify.LocalStorage.set(KEYS.password, pw.value);
    Spicetify.LocalStorage.set(KEYS.userid, uid.value.trim());
    notify("Sanya Play: saved");
    Spicetify.PopupModal.hide();
  };
  wrap.appendChild(save);

  Spicetify.PopupModal.display({ title: "Sanya Play settings", content: wrap });
}

// v3 module entry point — runs after the client is up, so the wrapper APIs exist.
export async function load() {
  // Right-click a track / album / playlist / the now-playing track -> Play on Sanya.
  new Spicetify.ContextMenuV2.Item({
    children: "Play on Sanya",
    leadingIcon: "play",
    onClick: (context) => send(menuUri(context.props)),
    shouldAdd: (props) => uriToUrl(menuUri(props)) !== null,
  }).register();

  // Settings entry in the profile menu.
  if (Spicetify.Menu && Spicetify.Menu.Item) {
    new Spicetify.Menu.Item("Sanya Play settings", false, openSettings).register();
  }

  await keepClassicMenus().catch((e) => console.warn("Sanya Play: couldn't keep classic menus", e));

  console.log("Sanya Play (v3 module) loaded");
}
