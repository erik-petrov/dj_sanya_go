// Run: node spicetify/sanya-play.check.mjs
// Which context menus get "Play on Sanya", and what clicking it sends to the bot.
import assert from "node:assert/strict";

let item;
const sent = [];
const overrides = [];
const menuFlag = { source: "web", name: "enableContextMenuLayoutV2", localValue: true };
globalThis.Spicetify = {
  ContextMenuV2: { Item: class { constructor(o) { item = o; } register() {} } },
  Player: { data: { item: { uri: "spotify:track:NOW" } } },
  Platform: {
    RemoteConfigDebugAPI: {
      getProperties: async () => [{ source: "native", name: "enableContextMenuLayoutV2", localValue: true }, menuFlag],
      setOverride: async (o) => overrides.push(o),
    },
  },
  LocalStorage: { get: (k) => k }, // every setting filled in
  showNotification() {},
};
globalThis.fetch = async (_, o) => {
  sent.push(JSON.parse(o.body).content.split(" ").pop());
  return { ok: true };
};
const { load } = await import("./sanya-play/index.js");
await load();

const url = (p) => "https://open.spotify.com/" + p;
const shown = [
  [{ canToggleCanvas: false }, url("track/NOW")], // bottom bar: no URI, uses the player
  [{ context: {}, item: { uri: "spotify:track:C" }, canToggleCanvas: true }, url("track/C")], // its own track wins
  [{ uri: "spotify:track:A" }, url("track/A")],
  [{ uris: ["spotify:album:B"] }, url("album/B")],
  [{ reference: { uri: "spotify:playlist:P" } }, url("playlist/P")],
];
for (const [props, want] of shown) {
  assert.ok(item.shouldAdd(props), `should show for ${JSON.stringify(props)}`);
  await item.onClick({ props });
  assert.equal(sent.pop(), want);
}
const hidden = [undefined, {}, { uris: ["spotify:track:A", "spotify:track:B"] }, { uri: "spotify:artist:X" }];
for (const props of hidden) assert.ok(!item.shouldAdd(props), `should hide for ${JSON.stringify(props)}`);

Spicetify.Player.data = { item: { uri: "spotify:ad:Z" } }; // an ad is playing
assert.ok(!item.shouldAdd({ canToggleCanvas: false }));
Spicetify.Player.data = {}; // nothing playing
assert.ok(!item.shouldAdd({ canToggleCanvas: false }));
// Spotify's new menu layout gets switched back off, and only once.
assert.deepEqual(overrides, [{ ref: menuFlag, value: false }]);
menuFlag.localValue = false;
await load();
assert.equal(overrides.length, 1);
console.log("ok");
