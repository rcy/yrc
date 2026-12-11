# Issues

## Channel forwards (470 ERR_LINKCHANNEL) aren't handled

Joining a channel that forwards elsewhere, e.g. `yrc -j '##linux'` on Libera:

```
:server 470 me ##linux #linux :Forwarding to another channel
```

The server then sends a normal JOIN for `#linux`, so yrcd ends up in `#linux`,
but:

1. **Unclear message.** The generic numeric handler joins the params, so
   `##linux` shows `##linux #linux Forwarding to another channel`. It should
   read like `→ forwarded to #linux`.
2. **Autojoin keeps the old name.** `##linux` stays in the autojoin table, so
   every reconnect asks for it and gets forwarded again; if the forward is ever
   removed we'd join a dead channel. On 470, replace the requested channel with
   the target in autojoin.
3. **yrc stays on the dead buffer.** After `yrc -j '##linux'` the TUI keeps
   showing `##linux` (never joined) while the conversation is in `#linux`. On
   a forward, yrc should switch to the target buffer and note
   "forwarded from ##linux".

Where: (1) and (2) in `internal/irc/irc.go` (470 is in `joinErrors`) and core
autojoin; (3) in `cmd/yrc` (watch for the target buffer after a join).
Workaround: `yrc open linux` opens `#linux` once it exists.

## "Seen" is too generous in some clients

All clients share one read marker per buffer (it only moves forward), so a
client that marks too eagerly hides messages from every other client,
including `yrc unread`.

1. **Web UI ignores scroll position.** It marks the current buffer read
   whenever the window is focused, even if the log is scrolled up and the new
   messages are off screen. It should require focused + visible + scrolled to
   the bottom, and show "↓ N new" when scrolled up, like the TUI.
2. **TUI under tmux without focus events.** tmux only forwards focus changes
   with `set -g focus-events on`; without it yrc never gets FocusMsg/BlurMsg,
   treats the pane as always focused, and a `yrc open` left in a background
   pane marks everything read as it arrives. tmux also reports focus per
   client, not per pane, so an inactive split can still count as focused.
   At least: if no focus report ever arrives, show a one-time hint about
   `focus-events`.
3. **Web UI mark-read debounce is shared across buffers.** `markRead` uses a
   single 300 ms timer, so switching buffers within that window cancels the
   pending mark for the previous buffer. (Errs toward leaving things unread;
   should be one timer per buffer.)
