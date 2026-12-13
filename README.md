# yrc

IRC in two parts:

- **The server** (`yrc server start`) stays connected to your IRC networks around the clock and keeps the history in SQLite.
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

## More

- **Your own nick:** `yrc net set libera --nick yournick`.
- **Another network:** `yrc net add oftc irc.oftc.net`.
- **Scripts:** `yrc send`, `yrc log -f`, `yrc unread` and `yrc search` work from scripts too.
- **Everything else:** run `yrc --help` for all commands, or `yrc <command> --help` for one of them.
