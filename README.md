# yrc

IRC (and Discord) in two parts:

- **The server** (`yrc server start`) stays connected to your IRC networks, and to Discord if you like, around the clock and keeps the history in SQLite.
- **The clients** talk to it: the `yrc` command and its terminal UI, a web UI, and an Emacs client. Close them whenever you like; the server keeps listening, and they pick up where you left off.

It's all one program, `yrc`.

## Install

```sh
go install github.com/rcy/yrc/cmd/yrc@latest
```

## Start the server (terminal 1)

The server and every client share a token, a secret you make up. Set it in both terminals, or in your shell profile:

```sh
export YRC_TOKEN=pick-a-long-random-secret
yrc server start
```

The server listens on `127.0.0.1:8080` and keeps its database in `yrc.db` in the current directory (`--listen` and `--db` change them).

On a first start, with no networks yet, it connects to [Libera.Chat](https://libera.chat) as a guest nick like `yrc4821` and joins `#yrc`, so there's somewhere to say hello. Leave it running.

## See your channels (terminal 2)

```sh
export YRC_TOKEN=pick-a-long-random-secret   # the same token
yrc
```

`yrc` on its own (or `yrc ls`) lists every network with its channels and private chats, whether you're in them, and how many messages are unread:

```
libera  connected as yrc4821
  #yrc  ● joined  12 members	3 unread
```

## Open a channel in the terminal UI

```sh
yrc open yrc
```

`yrc` means `#yrc` here; quote the `#` if you type it (`yrc open '#yrc'`), since the shell treats it as a comment. Type a line and press Enter to send it.

- `/me waves` sends an action.
- `/join` joins the channel you're looking at; `/part` leaves it.
- PgUp and PgDn scroll back through the history.
- `/exit` or Ctrl+C closes the terminal UI. The server stays in the channel.

To join a new channel and open it in one go: `yrc open -j emacs`.

## Open the web UI

```sh
yrc web
```

This opens the server's web UI in your browser. It asks for the token the first time and remembers it.

## The Emacs client

The Emacs client is a single file, [`contrib/emacs/yrc.el`](contrib/emacs/yrc.el). `yrc elisp` prints its download URL:

```sh
curl -O $(yrc elisp)
```

It needs the `websocket` package from GNU ELPA (`M-x package-install RET websocket RET`). Then load it and connect:

```elisp
(load "/path/to/yrc.el")
```

Then run `M-x yrc-connect`.

It reads `YRC_TOKEN` (or set `yrc-token`) and connects to `ws://127.0.0.1:8080/ws` (or set `yrc-url`). The file's header lists its keys and commands.

## Discord

yrc can also follow your Discord account: its servers' channels and your DMs, alongside IRC.

> **Before you log in:** this logs yrc in to Discord *as you*. Discord's terms don't allow third-party clients on user accounts. Accounts that read and post normally are rarely acted on, but the worst case is a banned account. The yrc server keeps the login (a token, as good as your password) until you remove it with `yrc net rm discord`.

Log in by scanning a QR code with the Discord app on your phone:

```sh
yrc discord login
```

In the app, tap the QR code icon (or Settings ▸ Scan QR Code) and approve. If you can't scan, `yrc discord login --with-token` asks for your account's token instead.

Nothing is joined at first. List the channels you can read, by server, and join the ones you want:

```sh
yrc discord channels          # or: yrc discord channels rust
yrc join rust/general
yrc open rust/general
```

Channels are named `server/channel`, with the server's name shortened (`Rust Programming Language` becomes `rust-programming-language`). Joining shows the channel's recent messages.

DMs work like private chats on IRC:

```sh
yrc discord dms               # your DMs, newest first
yrc open @alice
```

`yrc open @someone` also starts a new DM with a friend, or someone in a server you share (use their username, not their display name).

A few things happen on their own:

- **Mentions and DMs always arrive**, even from channels you haven't joined, and count as highlights.
- **Reading is shared with Discord.** Reading in yrc clears the badge in the Discord app, and reading there clears it in yrc.
- **Channels you muted on Discord** show their messages but don't count as unread.
- **Renamed channels and servers** keep their history and stay joined.

## More

- **Your own nick:** `yrc net set libera --nick yournick`.
- **Another network:** `yrc net add oftc irc.oftc.net`.
- **Quiet channels:** `yrc ignore <channel>` leaves it out of `yrc unread` (`yrc unread <channel>` still reads it); `yrc unignore` undoes it.
- **Logs since a time:** `yrc log --since 2h emb` prints all of #emb's messages from the last two hours, with no line limit; `--since` also takes a date and time like `'2026-12-31 10:00'` or RFC3339.
- **Scripts:** `yrc send`, `yrc log -f`, `yrc unread` and `yrc search` work from scripts too.
- **Everything else:** run `yrc --help` for all commands, or `yrc <command> --help` for one of them.
