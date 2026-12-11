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
Workaround: `yrc linux` opens `#linux` once it exists.
