# mywagua

mywagua is a WhatsApp bridge for Node.js. It is written in Go and built as a
native Node.js addon (a `.node` file). A Node.js program loads it and can then
send and receive WhatsApp messages.

mywagua also has a built-in web panel. The panel looks like WhatsApp Web and
runs inside the same process. It is off by default. You turn it on with
environment variables (see below).

## Features

### Bridge

- Connect one or more WhatsApp accounts.
- Send text, photos, videos, audio, voice notes, stickers, and documents.
- Receive messages and events as JSON.
- Reply to a message with a quote.
- Mention people in groups.
- Set your own profile photo and profile name.
- Read group and contact information.

### Web panel

- Tabs for chats, groups, status updates, and accounts.
- Switch between your own accounts.
- Read and send messages, with live updates.
- Swipe a message to reply to it.
- Send photos, videos, documents, and voice notes.
- View and post status updates.
- Mark all status updates as seen. The senders can see that you saw them.
- Click a name, a photo, or an `@mention` to open that person's profile.
- Click a quoted message to scroll to the original message.
- Settings for theme, wallpaper, text size, language, and notifications.
- Three languages: Indonesian, English, and Javanese.
- Edit your own profile photo, name, and about text.
- Media is not downloaded on its own. You tap to download it. In the data
  usage settings you can turn on auto-download for photos, videos, stickers,
  and audio, one switch for each type.
- Deleted messages keep their text and get a red marker.
- Animations on tabs, pages, menus, and new messages.

## Build

You need Go and the Node.js header files.

```bash
CGO_CFLAGS="-I$HOME/mywagua-build/node-include -I$HOME/mywagua-build/node-include/node" \
  go build -buildmode=c-shared -o main.node .
```

This makes `main.node`. Put it next to the JavaScript files that load it.

## Turn on the web panel

The panel is off by default. Set these environment variables in the
environment of the Node.js process, then start or restart the process.

| Variable | What it does |
| --- | --- |
| `MYWAGUA_WEB_PORT` | Port for the panel, for example `3100`. |
| `MYWAGUA_WEB_BIND` | Address to listen on. Use a private address, for example your Tailscale IP. |
| `MYWAGUA_WEB_DEVICE` | Which accounts the panel may show. See the warning below. |
| `MYWAGUA_WEB_DB` | Path of the panel database file, for example `/home/you/wa33/web.db`. |
| `MYWAGUA_WEB_TOKEN` | Secret token for logging in to the panel. |

Example:

```bash
export MYWAGUA_WEB_PORT=3100
export MYWAGUA_WEB_BIND=100.x.x.x
export MYWAGUA_WEB_DEVICE=628xxxxxxxxxx
export MYWAGUA_WEB_DB=/home/you/wa33/web.db
export MYWAGUA_WEB_TOKEN=change-this-to-a-long-secret
```

Important: the variables must be in the real environment of the process.
Reading a `.env` file inside Node.js is not enough, because the Go code reads
the process environment. If you use pm2, export the variables first, then run
`pm2 restart <app> --update-env` and `pm2 save`.

Then open `http://<bind-address>:<port>/` in a browser and log in with the
token.

## Security notes

- The panel can read and send messages. Treat the token like a password.
- Do not expose the panel to the public internet. Bind it to a private
  address, such as a Tailscale IP, or put it behind a trusted proxy.
- `MYWAGUA_WEB_DEVICE` controls which accounts the panel shows. Write the
  exact phone numbers of your own accounts, separated by commas, for
  example `628xxxxxxxxxx,628yyyyyyyyyy`.

> **Warning:** in the current code, `MYWAGUA_WEB_DEVICE=*`, `all`, `semua`,
> or an empty value means **every live session** is shown in the panel. That
> includes accounts other people paired with the bot. Their chats would be
> readable and usable from the panel. Only use a wildcard if you fully
> understand this and every session is yours. The safe choice is to list
> your own numbers one by one.

- Keep the database file and the token out of git.
- Voice note recording in the browser needs a secure context. On plain
  `http://` the browser may block the microphone. In that case the panel lets
  you pick an audio file instead, and it is still sent as a voice note.

## Project layout

| Path | What it is |
| --- | --- |
| `main.go` | Node.js addon entry points, account map, event queue. |
| `conn.go` | WhatsApp connection and send methods. |
| `web.go` | Web panel server, API, and message store. |
| `webmode_patch.go` | Account selection rules for the web panel. |
| `webui/index.html` | The whole web panel front end in one file. |
| `index.js`, `message.js`, `simple.js`, `thumbnail.js` | JavaScript side of the bridge. |
| `third_party/hypermeow` | Vendored WhatsApp library, with local patches. |
| `napi-go` | Helper code for the Node.js native API. |

## License

The vendored library in `third_party/hypermeow` keeps its own license. See
the license file in that folder.
