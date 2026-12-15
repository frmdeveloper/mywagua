<div align="center">

<img src="assets/bukankahinimy.jpg" width="30%" alt="mywagua">

<h1>mywagua</h1>

<p><strong>A WhatsApp bot bridge for Node.js, written in Go.</strong></p>

<p>Pair accounts, receive messages and events, and send text and media<br>
from your own Node.js bot. A WhatsApp Web–style chat panel is included below.</p>

<p>
  <a href="#install-from-source">Install</a> ·
  <a href="#example-bot">Example bot</a> ·
  <a href="#api-notes">API notes</a> ·
  <a href="#web-chat-panel">Web chat panel</a> ·
  <a href="#troubleshooting">Troubleshooting</a>
</p>

</div>

---

mywagua is a native Node.js addon (a `.node` file). Your Node.js program
loads it, connects one or more WhatsApp accounts, and then works like a
bot: it receives messages and events, and it can send replies, photos,
videos, voice notes, stickers, and documents.

Everything runs in one process. There is no separate WhatsApp service to
install or keep alive.

## Highlights

| | |
| --- | --- |
| 🔌 **Native Go bridge** | Go core, loaded by Node.js as a `.node` addon. No browser automation. |
| 👥 **Multi-account** | Many paired accounts in one process, one client per device. |
| 🔗 **Easy pairing** | Pair with a phone-number code, then the session is saved. |
| 📩 **Events as JSON** | Messages, connection, and pairing events through one callback. |
| 📤 **Send anything** | Text, photo, video, audio, voice note, sticker, and document, with captions and quotes. |
| 🏷️ **Mentions and profile** | Mention people in groups, set your profile photo and name. |
| 💬 **Bonus: web chat panel** | A WhatsApp Web–style panel in the same process, off by default. See [below](#web-chat-panel). |

## Table of contents

- [Bot features](#bot-features)
- [Requirements](#requirements)
- [Install from source](#install-from-source)
- [Use it in Node.js](#use-it-in-nodejs)
- [Configuration](#configuration)
- [Data files](#data-files)
- [Update](#update)
- [Web chat panel](#web-chat-panel)
- [Troubleshooting](#troubleshooting)
- [Project layout](#project-layout)
- [Development](#development)
- [License](#license)
## Bot features

- Connect one or more WhatsApp accounts in one process.
- Send text, photos, videos, audio, voice notes, stickers, and documents.
- Receive messages and events as JSON.
- Reply to a message with a quote.
- Mention people in groups.
- Set your own profile photo and profile name.
- Read group and contact information.
## Requirements

| Tool | Version |
| --- | --- |
| Go | 1.26 or newer (see `go.mod`) |
| Node.js | A current LTS release |
| C compiler | `gcc` or `clang` (the build uses cgo) |
| OS | Linux |

You also need the Node.js header files (`node_api.h` and friends) so the C
compiler can build the addon. Many systems already have them. If the build
says it cannot find `node_api.h`, install the headers first, for example:

```bash
# Debian / Ubuntu
sudo apt install nodejs-dev build-essential

# or download the headers for your Node.js version
npx node-gyp install
```
## Install from source

Clone the repository and build the addon:

```bash
git clone https://github.com/frmdeveloper/mywagua.git
cd mywagua
go build -buildmode=c-shared -o main.node .
```

This creates `main.node` in the project folder. Keep it next to the
JavaScript files (`index.js` loads `./main.node`).

If the compiler cannot find the Node.js headers, point it at them with
`CGO_CFLAGS`. Adjust the path to where your headers are:

```bash
CGO_CFLAGS="-I/path/to/node-include -I/path/to/node-include/node" \
  go build -buildmode=c-shared -o main.node .
```

Notes:

- The build needs network access the first time, so Go can download the
  modules listed in `go.mod`. After that, the module cache is reused.
- `package.json` also has a `build` script that runs the same `go build`
  command, and a `postinstall` script that builds the addon when the package
  is installed with npm.
- The output is a native binary for your machine. Build it on the same kind
  of machine (same OS and CPU) where you will run it.
## Use it in Node.js

The package is an ES module. The entry point is `index.js`, which exports a
`Container` and a `makeClient` helper. The container stores the paired
devices (sessions). With no arguments it uses a SQLite file named
`mywagua.db` in the working folder.

### Example bot

Save this as `bot.js` next to `index.js`, then run `node bot.js`. On the
first run it prints a pairing code: open WhatsApp on your phone, go to
**Linked devices > Link a device > Link with phone number instead**, and
type the code. After that the session is saved and the next runs connect
on their own.

```js
import { readFileSync } from "fs"
import { Container, makeClient } from "./index.js"

const container = Container("sqlite3", "file:mywagua.db")
const device = container.GetFirstDevice() || container.PutDevice()
const client = makeClient(device)

client.Event(async ({ type, evt }) => {
    if (type === "*events.Connected") {
        console.log("Connected as", client.Store().ID)
    }
    if (type === "*events.PairSuccess") {
        console.log("Paired as", evt.ID)
    }
    if (type !== "*events.Message") return

    const m = await client.simple(client, evt)
    if (m.fromMe || !m.text) return
    console.log(m.pushname, ":", m.text)

    if (m.text === "ping") {
        await client.sendMessage(m.from, { text: "pong" }, { quoted: evt })
    }
    if (m.text === "photo") {
        await client.sendMessage(m.from, {
            image: readFileSync("./photo.jpg"),
            caption: "Here you go",
        })
    }
})

client.Connect()

if (!client.IsLoggedIn()) {
    const code = client.PairPhone("6281234567890") // your number
    console.log("Pairing code:", code)
}
```

### API notes

Things to know:

- `client.Event(callback)` gives you every event as `{ type, evt }`.
  Message events have the type `"*events.Message"`.
- `client.simple(client, evt)` turns a raw message event into a simple
  object: `m.from` (chat JID), `m.sender`, `m.pushname`, `m.text`,
  `m.isGroup`, and more.
- `client.sendMessage(jid, content, options)` sends a message. Content can
  be `{ text }`, `{ image }`, `{ video }`, `{ audio }`, `{ sticker }`, or
  `{ document }`. Media can be a `Buffer`, `{ url: "https://..." }`, or
  `{ url: "./file.jpg" }` for a local file. Add `caption` for media.
- Pass `{ quoted: evt }` as options to reply with a quote.
- For more accounts, call `container.PutDevice()` again and make one
  client per device.

See `index.js`, `message.js`, and `simple.js` in this repository for the
full API surface.

> [!CAUTION]
> Keep the session database safe. Anyone who has it can use the paired
> WhatsApp accounts. Never commit it to git.
## Configuration

mywagua itself has no config file. You configure it in two places:

1. In your JavaScript code, when you create the container and the client
   (storage driver, database path, log level, client options).
2. With the `MYWAGUA_WEB_*` environment variables, for the web panel only.

Panel settings that you change inside the panel (theme, wallpaper, text
size, language, auto-download switches) are stored in the browser, not on
the server. They are per browser.
## Data files

| File | What it holds |
| --- | --- |
| Session database (default `mywagua.db`) | Paired WhatsApp devices and keys. |
| Panel database (`MYWAGUA_WEB_DB`) | Chats, messages, and status updates shown in the panel. |
| Media cache (next to the panel database) | Media files you downloaded from the panel. |

The panel only stores messages it sees while it is running. Old chat
history from before the panel was turned on is not loaded on its own. You
can ask the panel to sync older messages for a chat; the phone must be
online for that to work.

To save disk space, media is not downloaded automatically. You can clear
the media cache from the panel settings (data usage page).
## Update

To update to a newer version:

```bash
cd mywagua
git pull
go build -buildmode=c-shared -o main.node .
```

Then restart your bot process. If you use pm2:

```bash
pm2 restart your-bot --update-env
```

Your session database and panel database are not touched by the update.
Back them up before updating, just in case.

---

The bot above is the main thing. Everything below this line is the
optional web chat panel that ships inside the same addon.

## Web chat panel

### Panel features

- Tabs for chats, groups, status updates, and accounts.
- Switch between your own accounts.
- Read and send messages, with live updates.
- Swipe a message to reply to it. Click a quoted message to scroll to the
  original message.
- Send photos, videos, documents, and voice notes.
- View and post status updates.
- Mark all status updates as seen. The senders can see that you saw them.
- Click a name, a profile photo, or an `@mention` to open that person's
  profile.
- Settings for theme, wallpaper, text size, language, and notifications.
- Three languages: Indonesian, English, and Javanese.
- Edit your own profile photo, name, and about text.
- Media is not downloaded on its own. You tap to download it. In the data
  usage settings you can turn on auto-download for photos, videos, stickers,
  and audio, one switch for each type.
- Deleted messages keep their text and get a red marker.
- Animations on tabs, pages, menus, and new messages.

### Screenshots

Panel previews with sample data:

<p align="center">
  <img src="assets/panel-desktop.png" width="100%" alt="Web panel on desktop, chatting with Rifki Mekanik">
  <br>
  <em>Desktop (16:9): chat list and conversation</em>
</p>

<table>
  <tr>
    <td align="center" width="50%">
      <img src="assets/panel-mobile.png" width="72%" alt="Chat list on mobile with Rifki Mekanik and FRM Chan">
      <br><em>Mobile (9:16): chat list</em>
    </td>
    <td align="center" width="50%">
      <img src="assets/panel-mobile-chat.png" width="72%" alt="Conversation with Rifki Mekanik on mobile">
      <br><em>Mobile (9:16): conversation</em>
    </td>
  </tr>
  <tr>
    <td align="center" width="50%">
      <img src="assets/panel-groups.png" width="72%" alt="Group list on mobile">
      <br><em>Mobile (9:16): groups</em>
    </td>
    <td align="center" width="50%">
      <img src="assets/panel-status.png" width="72%" alt="Status page on mobile with viewed and not viewed sections">
      <br><em>Mobile (9:16): status</em>
    </td>
  </tr>
  <tr>
    <td align="center" width="50%">
      <img src="assets/panel-status-viewer.png" width="72%" alt="Status viewer on mobile, Rifki Mekanik status photo with caption">
      <br><em>Mobile (9:16): status viewer</em>
    </td>
    <td align="center" width="50%">
      <img src="assets/panel-mobile-reply-status.png" width="72%" alt="Private chat replying to a status, with status quote thumbnail">
      <br><em>Mobile (9:16): reply to status</em>
    </td>
  </tr>
  <tr>
    <td align="center" width="50%">
      <img src="assets/panel-account.png" width="72%" alt="Account tab on mobile with Elfa Chan and FRM Chan">
      <br><em>Mobile (9:16): account</em>
    </td>
    <td align="center" width="50%">
      <img src="assets/panel-settings.png" width="72%" alt="Settings page on mobile">
      <br><em>Mobile (9:16): settings</em>
    </td>
  </tr>
</table>

### Turn it on

The panel is off by default. To turn it on, set the environment variables
below in the environment of the Node.js process, then start or restart the
process.

| Variable | What it does |
| --- | --- |
| `MYWAGUA_WEB_PORT` | Port for the panel, for example `3100`. |
| `MYWAGUA_WEB_BIND` | Address to listen on. Use a private address, for example your Tailscale IP. |
| `MYWAGUA_WEB_DEVICE` | Which accounts the panel may show. See the warning below. |
| `MYWAGUA_WEB_DB` | Path of the panel database file, for example `/home/you/bot/web.db`. |
| `MYWAGUA_WEB_TOKEN` | Secret token for logging in to the panel. |

Example:

```bash
export MYWAGUA_WEB_PORT=3100
export MYWAGUA_WEB_BIND=100.x.x.x
export MYWAGUA_WEB_DEVICE=628xxxxxxxxxx
export MYWAGUA_WEB_DB=/home/you/bot/web.db
export MYWAGUA_WEB_TOKEN=choose-a-long-random-token
node your-bot.js
```

Then open `http://<bind-address>:<port>/` in a browser and log in with the
token. The first login asks for the token only. After that, the panel shows
the accounts listed in `MYWAGUA_WEB_DEVICE`.

### Important: the variables must be in the process environment

> [!IMPORTANT]
> Reading a `.env` file inside Node.js is not enough, because the Go code
> reads the real process environment, not Node.js variables. Export the
> variables in your shell or service file before starting the bot.

If you use pm2, export the variables first, then restart with
`--update-env` and save:

```bash
eval "export $(grep ^MYWAGUA_WEB .env | tr '\n' ' ')"
pm2 restart your-bot --update-env
pm2 save
```

### Which accounts the panel shows

`MYWAGUA_WEB_DEVICE` controls which accounts the panel shows. Write the
exact phone numbers of your own accounts, separated by commas:

```bash
export MYWAGUA_WEB_DEVICE=628xxxxxxxxxx,628yyyyyyyyyy
```

> [!WARNING]
> In the current code, `MYWAGUA_WEB_DEVICE=*`, `all`, `semua`, or an empty
> value means **every live session** is shown in the panel. That includes
> accounts other people paired with the bot. Their chats would be readable
> and usable from the panel. Only use a wildcard if you fully understand
> this and every session is yours. The safe choice is to list your own
> numbers one by one.

### Security notes

- 🔑 The panel can read and send messages. Treat the token like a password.
- 🔒 Do not expose the panel to the public internet. Bind it to a private
  address, such as a Tailscale IP, or put it behind a trusted proxy.
- 🗄️ Keep the panel database file and the token out of git.
- 🎙️ Voice note recording in the browser needs a secure context. On plain
  `http://` the browser may block the microphone. In that case the panel
  lets you pick an audio file instead, and it is still sent as a voice note.
## Troubleshooting

<details>
<summary><strong>The panel does not start</strong></summary>

Check that all `MYWAGUA_WEB_*` variables are in the real environment of the
process (see the note above). A `.env` file loaded by Node.js alone does
not reach the Go code. Also check the bot log for a line saying the panel
is listening.

</details>

<details>
<summary><strong>Port already in use</strong></summary>

Another program is using `MYWAGUA_WEB_PORT`, or an old copy of the bot is
still running. Stop the old process or choose a different port.

</details>

<details>
<summary><strong>No account shows in the panel</strong></summary>

`MYWAGUA_WEB_DEVICE` must list the exact phone numbers of paired, connected
accounts. A wrong number, or an account that is not connected yet, shows
nothing. Fix the value and restart the process.

</details>

<details>
<summary><strong>The build cannot find <code>node_api.h</code></strong></summary>

Install the Node.js headers (see [Requirements](#requirements)) or set
`CGO_CFLAGS` to the folder that contains them (see
[Install from source](#install-from-source)).

</details>

<details>
<summary><strong>Media shows a download button instead of the photo or video</strong></summary>

That is normal. Media is downloaded only when you tap it, to save disk
space. You can turn on auto-download per type in the panel settings, under
data usage.

</details>

<details>
<summary><strong>The microphone does not work in the panel</strong></summary>

Browsers only allow microphone access in a secure context (HTTPS or
localhost). On plain HTTP over a private network it may be blocked. Pick an
audio file instead; it is sent as a voice note.

</details>
## Project layout

| Path | What it is |
| --- | --- |
| `main.go` | Node.js addon entry points, account map, event queue. |
| `conn.go` | WhatsApp connection and send methods. |
| `web.go` | Web panel server, API, and message store. |
| `webmode_patch.go` | Account selection rules for the web panel. |
| `webui/index.html` | The whole web panel front end in one file. |
| `index.js` | JavaScript entry point. Loads `main.node`. |
| `simple.js`, `message.js`, `thumbnail.js` | JavaScript helpers for messages. |
| `napi-go` | Helper code for the Node.js native API. |
| `third_party/hypermeow` | Vendored WhatsApp library, with local patches. |
| `assets/` | Images used in this README. |
## Development

Run the Go tests with:

```bash
go test ./...
```

The web panel front end is a single file, `webui/index.html`. It is embedded
into the addon at build time, so after editing it you must rebuild
`main.node` and restart the bot to see the change.
## License

The vendored library in `third_party/hypermeow` and the helper code in
`napi-go` keep their own licenses. See the license files in those folders.

---

<div align="center">

<p>Made with Go + Node.js ·
<a href="#install-from-source">Install</a> ·
<a href="#example-bot">Example bot</a> ·
<a href="#web-chat-panel">Web chat panel</a> ·
<a href="#troubleshooting">Troubleshooting</a></p>

</div>
