;;; yrc.el --- a small Emacs client for the yrc IRC server -*- lexical-binding: t -*-

;; Version: 0.1.0
;; Package-Requires: ((emacs "27.1") (websocket "1.13"))
;; Keywords: comm
;; URL: https://github.com/rcy/yrc

;;; Commentary:

;; yrc is IRC in two parts: a server that stays connected to IRC and keeps
;; the history, and clients that talk to it over a WebSocket.  This is a
;; small client for Emacs, in the spirit of rcirc.el: one buffer per channel
;; or private chat, RET sends, and a handful of /commands.
;;
;; It needs the `websocket' package from GNU ELPA:
;;
;;   M-x package-install RET websocket RET
;;
;; Then:
;;
;;   M-x yrc-connect RET
;;
;; The URL defaults to ws://127.0.0.1:8080/ws and the token is read from
;; YRC_TOKEN, like the yrc command itself.  Both can be set in your init
;; file:
;;
;;   (setq yrc-url "ws://127.0.0.1:8080/ws")
;;   (setq yrc-token (getenv "YRC_TOKEN"))
;;
;; Keys in a yrc buffer:
;;
;;   RET       send the line
;;   C-a       the start of what you are typing, after the prompt
;;   TAB       complete a nick from the people in the buffer, never your
;;             own and most recently active first; at the start of the
;;             line it adds ": " for you.  TAB again cycles through the
;;             nicks that match.
;;   C-c C-b   browse a link from the buffer, the newest first, so
;;             C-c C-b RET opens the one just posted
;;   C-c C-j   join a channel
;;   C-c C-p   part from a channel
;;   C-c C-n   show who is in the channel
;;   C-c C-t   ignore activity in this buffer, or show it again
;;   C-c C-q   disconnect (IRC stays connected: the server keeps it)
;;   C-c C-SPC switch to the next buffer with unread messages, and back
;;             to where you started after the last one
;;   M-p, M-n  earlier and later input
;;
;; Links in messages are bold and clickable: RET or a click opens them.
;;
;; C-c C-SPC works in every buffer: `yrc-track-minor-mode' is a global
;; minor mode, on by default, and M-x yrc-track-minor-mode turns it off.
;;
;; Lines starting with / are commands: /me, /join, /part, and /msg.  // at
;; the start of a line sends a line that begins with a slash.  /join takes
;; the same targets as the yrc command: "emb", "#emb", or "libera/#emb" to
;; pick the network.
;;
;; Accepting a completion with RET never sends: the ": " goes in and you
;; keep typing.
;;
;; Buffers with unread messages are listed in every mode line, e.g.
;; "[#e,#v]", the newest first and bold when a message mentions you.
;; Each is shortened to the fewest characters that still tell it apart:
;; a long head shared with another channel becomes "e-d", the name they
;; are built on becomes "e", and a channel that exists on more than one
;; network gets the network in front.
;; A buffer shown in any window, with that window at the bottom (point on
;; the input line), counts as read: yrc tells the server, which clears the
;; entry for your other clients too.  Scroll up and new messages wait
;; until you come back down; killing a buffer takes it off the
;; list.
;;
;; C-c C-t in a buffer ignores its activity: it leaves the list and
;; C-c C-SPC skips it, while its own mode line says "ignored" next to
;; the count.  The setting is kept by the server, so it lasts across
;; sessions and applies to your other clients and to `yrc unread'.
;; C-c C-t again shows it.
;;
;; yrc also offers its nicks through `completion-at-point-functions', so a
;; completion framework that understands completion at point can complete
;; them too.  yrc does not change how those frameworks behave: a popup that
;; gets in the way in yrc buffers is turned off in your own init, e.g.
;;
;;   (setq company-global-modes '(not yrc-mode))
;;
;; If the connection drops, yrc reconnects by itself and the server replays
;; what was missed while Emacs was away.  It checks the connection every 15
;; seconds, so one that died quietly (the laptop slept, the network
;; changed) is noticed within half a minute.  Quitting Emacs has the same
;; effect: you stay on IRC, and the history is kept by the server.

;;; Code:

(require 'browse-url)
(require 'cl-lib)
(require 'json)
(require 'seq)
(require 'subr-x)
(require 'text-property-search)
(require 'websocket)

(defgroup yrc nil
  "A small Emacs client for the yrc IRC server."
  :group 'applications)

(defcustom yrc-url "ws://127.0.0.1:8080/ws"
  "The yrc server's WebSocket URL.
The yrc command reads the same setting from YRC_URL."
  :type 'string)

(defcustom yrc-token nil
  "Token for the yrc server.
When nil, YRC_TOKEN is used, and you are asked if that is unset too."
  :type '(choice (const :tag "From YRC_TOKEN" nil) string))

(defcustom yrc-history-limit 200
  "How many recent messages to fetch when a buffer is first shown."
  :type 'integer)

(defcustom yrc-prompt "> "
  "Prompt before the text you type in a yrc buffer."
  :type 'string)

(defface yrc-timestamp-face
  '((t :inherit shadow))
  "Face for the time in front of each message.")

(defcustom yrc-nick-colors
  ["#cd0000" "#00cd00" "#cdcd00" "#0000ee" "#cd00cd" "#00cdcd"
   "#ff0000" "#00ff00" "#ffff00" "#5c5cff" "#ff00ff" "#00ffff"]
  "Colors for other people's nicks, picked by hashing the nick.
The order matches the CLI client's hues: red, green, yellow, blue,
magenta and cyan, then their brighter versions."
  :type '(vector color))

(defface yrc-nick-face
  '((t :inherit font-lock-doc-face))
  "Base face for other people's nicks.
Each nick's foreground color comes from `yrc-nick-colors'.")

(defface yrc-my-nick-face
  '((t :inherit font-lock-keyword-face))
  "Face for your own nick.")

(defface yrc-nick-in-message
  '((t :inherit font-lock-type-face))
  "Face for a mention of your nick in someone else's message.")

(defface yrc-nick-in-message-full-line
  '((t :inherit bold))
  "Face for a whole message line that mentions your nick.")

(defface yrc-system-face
  '((t :inherit font-lock-comment-face))
  "Face for joins, parts, mode changes and other chatter.")

(defface yrc-error-face
  '((t :inherit error))
  "Face for errors reported by the server or the network.")

(defface yrc-url-face
  '((t :weight bold))
  "Face for links in messages.")

(defface yrc-activity-highlight-face
  '((t :inherit bold))
  "Face for a buffer in the mode line whose unread messages include a mention.")

(defcustom yrc-mirc-colors
  ["#ffffff" "#000000" "#00007f" "#009300" "#ff0000" "#7f0000" "#9c009c" "#fc7f00"
   "#ffff00" "#00fc00" "#009393" "#00ffff" "#0000fc" "#ff00ff" "#7f7f7f" "#a0a0a0"
   "#470000" "#472100" "#474700" "#324700" "#004700" "#00472c" "#004747" "#002747"
   "#000047" "#2e0047" "#470047" "#47002a" "#740000" "#743a00" "#747400" "#517400"
   "#007400" "#007449" "#007474" "#004074" "#000074" "#4b0074" "#740074" "#740045"
   "#b50000" "#b56300" "#b5b500" "#7db500" "#00b500" "#00b571" "#00b5b5" "#0063b5"
   "#0000b5" "#7500b5" "#b500b5" "#b5006b" "#ff0000" "#ff8c00" "#ffff00" "#b2ff00"
   "#00ff00" "#00ffa0" "#00ffff" "#008cff" "#0000ff" "#a500ff" "#ff00ff" "#ff0098"
   "#ff5959" "#ffb459" "#ffff71" "#cfff60" "#6fff6f" "#65ffc9" "#6dffff" "#59b4ff"
   "#5959ff" "#c459ff" "#ff66ff" "#ff59bc" "#ff9c9c" "#ffd39c" "#ffff9c" "#e2ff9c"
   "#9cff9c" "#9cffdb" "#9cffff" "#9cd3ff" "#9c9cff" "#dc9cff" "#ff9cff" "#ff94d3"
   "#000000" "#131313" "#282828" "#363636" "#4d4d4d" "#656565" "#818181" "#9f9f9f"
   "#bcbcbc" "#e2e2e2" "#ffffff"]
  "Colors for mIRC color codes, indexed from 0.
The first 16 are the classic mIRC palette; the rest are the extended
colors introduced in mIRC 6.17."
  :type '(vector color))

;;; Connection

(cl-defstruct (yrc--connection (:constructor yrc--make-connection))
  url token ws
  (last-id 0)                           ; newest event seen: the resume cursor
  (seq 0)
  connected ready closing
  was-ready                             ; non-nil once it has been live
  networks                              ; network id -> Network, as JSON alist
  buffers                               ; buffer id -> Emacs buffer
  views                                 ; buffer id -> BufferView, as JSON alist
  waiting                               ; buffer id -> event id it started waiting at
  pending                               ; request id -> reply callback
  ping-timer                            ; sends a ping every `yrc--ping-every'
  dial-timer                            ; gives up on a connect that takes too long
  retrying                              ; non-nil once a drop has been reported
  ping-dead)                            ; closes the socket if the ping goes unanswered

(defvar yrc--connection nil
  "The connection to the yrc server, or nil when not connected.")

(cl-defstruct (yrc--jump (:constructor yrc--make-jump))
  origin                                ; where the run goes back to
  last)                                 ; the buffer it moved to last, nil before the first move

(defvar yrc--jump nil
  "The run of buffers `yrc-next-activity-buffer' is walking, if any.")

(defun yrc--new-connection (url token)
  "Return a fresh, empty connection to URL with TOKEN."
  (let ((c (yrc--make-connection :url url :token token)))
    (setf (yrc--connection-networks c) (make-hash-table :test #'eql)
          (yrc--connection-buffers c) (make-hash-table :test #'eql)
          (yrc--connection-views c) (make-hash-table :test #'eql)
          (yrc--connection-waiting c) (make-hash-table :test #'eql)
          (yrc--connection-pending c) (make-hash-table :test #'equal))
    c))

(defun yrc-connected-p ()
  "Non-nil if yrc has an open connection to the server."
  (and yrc--connection (yrc--connection-connected yrc--connection)))

(defun yrc--request (op args &optional callback)
  "Send request OP with ARGS, and call CALLBACK with (DATA ERROR) on reply.
ARGS is an alist of JSON keys and values; nil values must be left out."
  (let* ((c (or yrc--connection (user-error "Not connected to the yrc server")))
         (id (format "%s-%d" op (cl-incf (yrc--connection-seq c))))
         (msg (append (list (cons 'op op) (cons 'id id)) args)))
    (when callback
      (puthash id callback (yrc--connection-pending c)))
    (condition-case err
        (yrc--send c msg)
      (error (remhash id (yrc--connection-pending c))
             (signal (car err) (cdr err))))
    id))

(defun yrc--send (c msg)
  "Send MSG as a JSON text frame on connection C."
  (let ((ws (yrc--connection-ws c)))
    (unless (and ws (websocket-openp ws))
      (user-error "Not connected to the yrc server"))
    (websocket-send-text ws (json-serialize msg))))

(defconst yrc--connect-timeout 15
  "Seconds to wait for a connection to the server before trying again.")

(defun yrc--dial (&optional since)
  "Open the WebSocket.  With SINCE, ask the server to replay what was missed."
  (let ((c (or yrc--connection (user-error "Not connected to the yrc server"))))
    (clrhash (yrc--connection-pending c))
    (setf (yrc--connection-ready c) nil
          (yrc--connection-ws c)
          (yrc--websocket-open
           (yrc--connection-url c)
           :on-open
           (lambda (ws)
             (yrc--stop-dial-timer c)
             (setf (yrc--connection-ws c) ws
                   (yrc--connection-connected c) t)
             (yrc--start-pinging c ws)
             (yrc--send c (append (list (cons 'op "hello")
                                        (cons 'token (yrc--connection-token c)))
                                  (when (and since (> since 0))
                                    (list (cons 'since since))))))
           :on-message
           (lambda (_ws frame)
             (when (eq c yrc--connection)
               (yrc--on-frame (websocket-frame-text frame))))
           :on-close
           (lambda (ws) (yrc--on-close c ws))
           :on-error
           (lambda (_ws type err)
             (when (yrc-connected-p)
               (message "yrc: %s (%s)" err type)))))
    (let ((ws (yrc--connection-ws c)))
      (setf (yrc--connection-dial-timer c)
            (run-at-time yrc--connect-timeout nil
                         (lambda ()
                           (setf (yrc--connection-dial-timer c) nil)
                           (when (and (eq ws (yrc--connection-ws c))
                                      (not (yrc--connection-connected c)))
                             (ignore-errors (websocket-close ws)))))))))

(defun yrc--stop-dial-timer (c)
  "Stop connection C's connect timeout."
  (when-let ((timer (yrc--connection-dial-timer c)))
    (cancel-timer timer)
    (setf (yrc--connection-dial-timer c) nil)))

(defun yrc--websocket-open (url &rest args)
  "Like `websocket-open' on URL with ARGS, but return without waiting.
`websocket-open' sends its handshake as soon as it has made the socket,
even with :nowait, and sending waits for the connection: with no network
that freezes Emacs until the connect times out, over a minute.  So hold
the handshake back, and send it when the socket is open.  Failures
arrive later, through :on-close.  Looking up the host name still waits,
but fails fast when there is no network."
  (let* ((handshake nil)
         (ws (cl-letf (((symbol-function 'websocket-ensure-handshake)
                        (lambda (&rest hargs) (setq handshake hargs))))
               (apply #'websocket-open url :nowait t args)))
         (conn (websocket-conn ws))
         (sentinel (process-sentinel conn)))
    (set-process-sentinel
     conn
     (lambda (proc change)
       (funcall sentinel proc change)
       (when (and handshake (eq (process-status proc) 'open))
         ;; The last argument is nowait: nil now, so it sends to an open socket.
         (let ((hargs (append (butlast handshake) (list nil))))
           (setq handshake nil)
           (apply #'websocket-ensure-handshake hargs)))))
    ws))

(defun yrc--on-close (c ws)
  "Handle connection C's WebSocket WS closing; reconnect unless quitting."
  (when (eq ws (yrc--connection-ws c))
    (yrc--stop-pinging c)
    (yrc--stop-dial-timer c)
    (setf (yrc--connection-ws c) nil
          (yrc--connection-connected c) nil)
    (unless (yrc--connection-closing c)
      (yrc--refresh-mode-lines)
      ;; Say so once, not on every failed retry.
      (unless (yrc--connection-retrying c)
        (setf (yrc--connection-retrying c) t)
        (if (not (yrc--connection-was-ready c))
            (message "yrc: can't reach %s, still trying (M-x yrc-disconnect to stop)"
                     (yrc--connection-url c))
          (message "yrc: disconnected, reconnecting…")))
      (run-at-time 2 nil #'yrc--reconnect))))

(defun yrc--reconnect ()
  "Try to reconnect after a dropped connection, retrying until it works."
  (when (and yrc--connection
             (not (yrc--connection-connected yrc--connection))
             (not (yrc--connection-closing yrc--connection)))
    (condition-case nil
        (yrc--dial (yrc--connection-last-id yrc--connection))
      (error (run-at-time 2 nil #'yrc--reconnect)))))

;;; Checking the connection is alive

(defconst yrc--ping-every 15
  "Seconds between checks that the connection is alive.")

(defconst yrc--ping-timeout 10
  "Seconds to wait for the server to answer a check.")

(defun yrc--start-pinging (c ws)
  "Check every `yrc--ping-every' seconds that WS, connection C's socket, works.
A connection can die without a word (the laptop slept, the network
changed) and still look open for minutes."
  (yrc--stop-pinging c)
  (setf (yrc--connection-ping-timer c)
        (run-at-time yrc--ping-every yrc--ping-every #'yrc--ping c ws)))

(defun yrc--stop-pinging (c)
  "Stop checking connection C."
  (dolist (timer (list (yrc--connection-ping-timer c)
                       (yrc--connection-ping-dead c)))
    (when timer
      (cancel-timer timer)))
  (setf (yrc--connection-ping-timer c) nil
        (yrc--connection-ping-dead c) nil))

(defun yrc--ping (c ws)
  "Ask the server for a reply on WS, and close WS if none comes in time.
Closing it reconnects, through `yrc--on-close'.  Any reply counts, even
an error from a server too old to know the op.  C is the connection."
  (when (and (eq c yrc--connection)
             (eq ws (yrc--connection-ws c))
             (not (yrc--connection-ping-dead c)))
    (setf (yrc--connection-ping-dead c)
          (run-at-time yrc--ping-timeout nil
                       (lambda ()
                         (setf (yrc--connection-ping-dead c) nil)
                         (when (eq ws (yrc--connection-ws c))
                           ;; `yrc--on-close' says it is reconnecting.
                           (ignore-errors (websocket-close ws))))))
    (ignore-errors
      (yrc--request "ping" nil
                    (lambda (_data _err)
                      (when-let ((timer (yrc--connection-ping-dead c)))
                        (cancel-timer timer)
                        (setf (yrc--connection-ping-dead c) nil)))))))

;;; Buffer state

(defvar-local yrc--id nil
  "This buffer's id on the server.")

(defvar-local yrc--network-id nil
  "The id of this buffer's network.")

(defvar-local yrc--kind nil
  "This buffer's kind: channel, query or server.")

(defvar-local yrc--target nil
  "The channel or nick this buffer talks to.")

(defvar-local yrc--log-start nil
  "Marker at the start of the log, above which older messages are inserted.")

(defvar-local yrc--prompt-start nil
  "Marker at the start of the prompt line.")

(defvar-local yrc--input-start nil
  "Marker where the text you type starts, just after the prompt.")

(defvar-local yrc--first-id nil
  "Id of the oldest event shown in this buffer.")

(defvar-local yrc--last-id nil
  "Id of the newest event shown in this buffer.")

(defvar-local yrc--history-loaded nil
  "Non-nil once this buffer's history has been fetched.")

(defvar-local yrc--history-pending nil
  "Non-nil while a history request is in flight.")

(defvar-local yrc--marked-id 0
  "Newest event id this buffer has reported as read.")

(defvar-local yrc--unread 0
  "Unread messages in this buffer, as counted by the server.")

(defvar-local yrc--highlights 0
  "Unread messages that mention us or are private messages.")

(defvar-local yrc--notify "all"
  "Whether activity here is announced: \"all\" or \"none\", as the server says.")

(defvar-local yrc--input-history nil
  "Lines sent from this buffer, newest first.")

(defvar-local yrc--history-index nil
  "Position in `yrc--input-history', or nil when not recalling.")

(defvar-local yrc--just-completed nil
  "Non-nil right after a nick completion ended the line.")

(defvar-local yrc--completion nil
  "The nick completion TAB is cycling through, a `yrc--nick-completion'.")

(defvar-local yrc--members nil
  "The nicks in this buffer, as the server last listed them.")

(defvar-local yrc--activity nil
  "Hash of downcased nick to the id of the last message they sent here.")

;;; Frames from the server

(defun yrc--on-frame (text)
  "Handle one frame, TEXT, from the server."
  (let ((frame (condition-case nil
                   (json-parse-string text :object-type 'alist :array-type 'list)
                 (error nil))))
    (when (listp frame)
      (pcase (alist-get 'type frame)
        ("snapshot" (yrc--on-snapshot (alist-get 'data frame)))
        ("event" (yrc--on-event (alist-get 'data frame)))
        ("buffer" (yrc--on-buffer (alist-get 'data frame)))
        ("network" (yrc--on-network (alist-get 'data frame)))
        ("network_removed" (yrc--on-network-removed (alist-get 'id (alist-get 'data frame))))
        ("members" (yrc--on-members (alist-get 'data frame)))
        ("member" (yrc--on-member (alist-get 'data frame)))
        ("unread" (yrc--on-unread (alist-get 'data frame)))
        ("read_marker" (yrc--on-read-marker (alist-get 'data frame)))
        ("reply" (yrc--on-reply frame))
        ("replay_gap" (yrc--on-replay-gap))
        ("ready" (yrc--on-ready))))))

(defun yrc--list (value)
  "VALUE as a list: JSON null and absent keys decode to non-lists."
  (if (listp value) value nil))

(defun yrc--on-snapshot (data)
  "Replace the networks and register the buffers in DATA."
  (let ((c yrc--connection))
    (clrhash (yrc--connection-networks c))
    (dolist (n (yrc--list (alist-get 'networks data)))
      (puthash (alist-get 'id n) n (yrc--connection-networks c)))
    (dolist (marker (yrc--list (alist-get 'read_markers data)))
      (puthash (string-to-number (symbol-name (car marker))) (cdr marker)
               (yrc--connection-waiting c)))
    (dolist (b (yrc--list (alist-get 'buffers data)))
      (yrc--register-buffer b))
    ;; When resuming, keep our own cursor: the replayed events have IDs at
    ;; or below the snapshot's last one.
    (unless (> (yrc--connection-last-id c) 0)
      (setf (yrc--connection-last-id c) (or (alist-get 'last_id data) 0)))))

(defun yrc--on-ready ()
  "Note that the snapshot and replay are done and we are live."
  (let ((c yrc--connection))
    (setf (yrc--connection-ready c) t
          (yrc--connection-was-ready c) t
          (yrc--connection-retrying c) nil)
    (yrc--refresh-mode-lines)
    (message "yrc: connected")))

(defun yrc--on-event (ev)
  "Insert the event EV in its buffer."
  (let ((id (alist-get 'id ev)))
    (when (and yrc--connection id (> id (yrc--connection-last-id yrc--connection)))
      (setf (yrc--connection-last-id yrc--connection) id))
    (when-let ((buf (yrc--buffer-by-id (alist-get 'buffer ev))))
      (with-current-buffer buf
        (yrc--insert-event ev)))))

(defun yrc--on-buffer (view)
  "Register the BufferView VIEW, and mention new chats."
  (let* ((c yrc--connection)
         (id (alist-get 'id view))
         (known (buffer-live-p (gethash id (yrc--connection-buffers c))))
         (buf (yrc--register-buffer view)))
    (when (and (not known)
               (yrc--connection-ready c)
               (equal (alist-get 'kind view) "query"))
      (message "yrc: new chat with %s" (alist-get 'name view)))
    buf))

(defun yrc--on-network (net)
  "Remember the network NET, and refresh the mode lines."
  (let ((c yrc--connection))
    (puthash (alist-get 'id net) net (yrc--connection-networks c))
    (dolist (buf (yrc--all-buffers))
      (when (buffer-live-p buf)
        (with-current-buffer buf
          (when (eql yrc--network-id (alist-get 'id net))
            (yrc--update-mode-line)))))
    (yrc--update-activity-string)))

(defun yrc--on-network-removed (id)
  "Forget network ID and kill its buffers."
  (let ((c yrc--connection))
    (remhash id (yrc--connection-networks c))
    (dolist (buf (yrc--all-buffers))
      (when (and (buffer-live-p buf)
                 (with-current-buffer buf (eql yrc--network-id id)))
        (remhash (buffer-local-value 'yrc--id buf) (yrc--connection-buffers c))
        (remhash (buffer-local-value 'yrc--id buf) (yrc--connection-views c))
        (kill-buffer buf)))
    (yrc--update-activity-string)))

(defun yrc--view-nicks (members)
  "Return the nicks in MEMBERS, a BufferView's member list."
  (delq nil (mapcar (lambda (member) (alist-get 'nick member))
                    (yrc--list members))))

(defun yrc--on-members (data)
  "Replace this buffer's nicks with the list in DATA."
  (when-let ((buf (yrc--buffer-by-id (alist-get 'buffer data))))
    (with-current-buffer buf
      (setq yrc--members (yrc--view-nicks (alist-get 'members data))))))

(defun yrc--on-member (data)
  "Add, remove or rename one nick, as DATA asks."
  (when-let ((buf (yrc--buffer-by-id (alist-get 'buffer data))))
    (with-current-buffer buf
      (let ((nick (alist-get 'nick data)))
        (pcase (alist-get 'op data)
          ("add" (unless (member nick yrc--members)
                   (push nick yrc--members)))
          ("remove"
           (setq yrc--members (delete nick yrc--members))
           (when yrc--activity
             (remhash (downcase nick) yrc--activity)))
          ("rename"
           (when-let ((new (alist-get 'new_nick data)))
             (setq yrc--members (delete nick (delete new yrc--members)))
             (push new yrc--members)
             (when yrc--activity
               (when-let ((id (gethash (downcase nick) yrc--activity)))
                 (remhash (downcase nick) yrc--activity)
                 (puthash (downcase new) id yrc--activity))))))))))

(defun yrc--on-unread (data)
  "Update the unread counts in DATA."
  (let* ((id (alist-get 'buffer data))
         (buf (yrc--buffer-by-id id))
         (unread (or (alist-get 'unread data) 0)))
    (yrc--note-unread id unread
                      (or (and buf (buffer-local-value 'yrc--last-id buf))
                          (yrc--connection-last-id yrc--connection)))
    (when buf
      (with-current-buffer buf
        (setq yrc--unread unread
              yrc--highlights (or (alist-get 'highlights data) 0))
        (yrc--update-mode-line)))
    (yrc--update-activity-string)))

(defun yrc--on-read-marker (data)
  "Update the read marker in DATA."
  (when-let ((buf (yrc--buffer-by-id (alist-get 'buffer data))))
    (with-current-buffer buf
      (setq yrc--marked-id (max (or yrc--marked-id 0)
                                (or (alist-get 'event_id data) 0))))))

(defun yrc--on-reply (frame)
  "Hand the reply in FRAME to the callback that asked for it."
  (let* ((c yrc--connection)
         (id (alist-get 'id frame))
         (cb (and c id (gethash id (yrc--connection-pending c))))
         (err (alist-get 'error frame)))
    (when (and c id)
      (remhash id (yrc--connection-pending c)))
    (cond (cb (funcall cb (alist-get 'data frame) err))
          (err (message "yrc: %s" err)))))

(defun yrc--on-replay-gap ()
  "Drop what we show and fetch recent history again."
  (dolist (buf (yrc--all-buffers))
    (when (buffer-live-p buf)
      (with-current-buffer buf
        (yrc--clear-log)
        (setq yrc--first-id nil yrc--last-id nil
              yrc--history-loaded nil yrc--history-pending nil)
        (when (get-buffer-window buf t)
          (yrc--ensure-history))))))

;;; Buffers

(defun yrc--all-buffers ()
  "Return all yrc buffers, in no particular order."
  (when yrc--connection
    (let (out)
      (maphash (lambda (_id buf) (push buf out))
               (yrc--connection-buffers yrc--connection))
      out)))

(defun yrc--buffer-by-id (id)
  "Return the buffer for server buffer ID, re-creating it if it was killed."
  (when yrc--connection
    (let ((buf (gethash id (yrc--connection-buffers yrc--connection))))
      (cond
       ((buffer-live-p buf) buf)
       ((when-let ((view (gethash id (yrc--connection-views yrc--connection))))
          (yrc--register-buffer view)))))))

(defun yrc--register-buffer (view)
  "Return the Emacs buffer for VIEW, creating it if needed, and update it."
  (let* ((c yrc--connection)
         (id (alist-get 'id view))
         (buf (gethash id (yrc--connection-buffers c))))
    (unless (buffer-live-p buf)
      (setq buf (yrc--create-buffer view))
      (puthash id buf (yrc--connection-buffers c)))
    (puthash id view (yrc--connection-views c))
    (yrc--update-buffer buf view)
    buf))

(defun yrc--buffer-name (view)
  "Return the Emacs buffer name for the server buffer VIEW."
  (let* ((name (or (alist-get 'name view) "?"))
         (net (gethash (alist-get 'network view)
                       (yrc--connection-networks yrc--connection)))
         (net-name (or (alist-get 'name net) "yrc")))
    (cond
     ((equal (alist-get 'kind view) "server") (format "*%s*" net-name))
     ((<= (hash-table-count (yrc--connection-networks yrc--connection)) 1) name)
     (t (format "%s/%s" net-name name)))))

(defun yrc--create-buffer (view)
  "Create a `yrc-mode' buffer for VIEW, without its history."
  (let ((buf (generate-new-buffer (yrc--buffer-name view))))
    (with-current-buffer buf
      (yrc-mode)
      (setq yrc--id (alist-get 'id view)
            yrc--network-id (alist-get 'network view)
            yrc--kind (alist-get 'kind view)
            yrc--target (alist-get 'name view)))
    buf))

(defun yrc--update-buffer (buf view)
  "Take the topic, unread counts and notify level of VIEW into BUF.
A view without a notify level counts as \"all\"."
  (with-current-buffer buf
    (setq yrc--unread (or (alist-get 'unread view) 0)
          yrc--highlights (or (alist-get 'highlights view) 0)
          yrc--notify (or (alist-get 'notify view) "all")
          header-line-format (when-let ((topic (alist-get 'topic view)))
                               (concat " " topic)))
    ;; Only full views carry members; patches leave them alone.
    (when (assq 'members view)
      (setq yrc--members (yrc--view-nicks (alist-get 'members view))))
    (yrc--update-mode-line))
  (yrc--note-unread (alist-get 'id view) (or (alist-get 'unread view) 0) 0)
  (yrc--update-activity-string))

(defun yrc--update-mode-line ()
  "Show this buffer's network status and unread count in the mode line."
  (let* ((c yrc--connection)
         (net (and c (gethash yrc--network-id (yrc--connection-networks c))))
         (status (cond ((not c) "disconnected")
                       ((yrc--connection-connected c) (or (alist-get 'status net) "?"))
                       (t "disconnected")))
         (parts (delq nil (list status
                                (when (> yrc--unread 0)
                                  (format "%d%s" yrc--unread
                                          (if (> yrc--highlights 0) "!" "")))
                                (when (equal yrc--notify "none") "ignored")))))
    (setq mode-line-process
          (when parts (list " " (mapconcat #'identity parts " "))))))

(defun yrc--refresh-mode-lines ()
  "Update every yrc buffer's mode line, and the activity string."
  (dolist (buf (yrc--all-buffers))
    (when (buffer-live-p buf)
      (with-current-buffer buf
        (yrc--update-mode-line))))
  (yrc--update-activity-string))

;;; Activity in the mode line

(defvar yrc--activity-string ""
  "Buffers with unread messages, shown in every mode line.
Empty when nothing is unread, so it takes no room.")
(put 'yrc--activity-string 'risky-local-variable t)
(add-to-list 'global-mode-string 'yrc--activity-string t)

(defun yrc--since-waiting (id)
  "Return the event id at which buffer ID started waiting to be read."
  (if yrc--connection
      (gethash id (yrc--connection-waiting yrc--connection) 0)
    0))

(defun yrc--note-unread (id unread since)
  "Keep the waiting order of buffer ID in step with its UNREAD count.
SINCE is the event id to order ID by when it has just become unread."
  (when yrc--connection
    (let ((waiting (yrc--connection-waiting yrc--connection)))
      (cond ((<= unread 0) (remhash id waiting))
            ((not (gethash id waiting))
             (puthash id since waiting))))))

(defun yrc--network-name (buf)
  "Return the name of BUF's network."
  (let ((net (and yrc--connection
                  (gethash (buffer-local-value 'yrc--network-id buf)
                           (yrc--connection-networks yrc--connection)))))
    (or (alist-get 'name net) "?")))

(defun yrc--activity-name (buf)
  "Return the name to show for BUF in the activity list.
That is its channel or nick, with no network in front of it; a server
buffer is named after its network."
  (if (equal (buffer-local-value 'yrc--kind buf) "server")
      (format "*%s*" (yrc--network-name buf))
    (or (buffer-local-value 'yrc--target buf) (buffer-name buf))))

(defun yrc--activity-parts (buf)
  "Return BUF's (MARKER . BODY) for the activity list.
MARKER is a channel's #, a server buffer's * or nothing for a nick.
BODY is the name without the marker."
  (let ((name (yrc--activity-name buf)))
    (cond ((equal (buffer-local-value 'yrc--kind buf) "server")
           (cons "*" (yrc--network-name buf)))
          ((memq (aref name 0) '(?# ?&))
           (cons (substring name 0 1) (substring name 1)))
          (t (cons "" name)))))

(defun yrc--common-prefix (a b)
  "Return how many characters A and B share from their start."
  (let ((i 0)
        (end (min (length a) (length b))))
    (while (and (< i end) (eq (aref a i) (aref b i)))
      (setq i (1+ i)))
    i))

(defun yrc--abbreviate (names)
  "Return an alist of each name in NAMES to the shortest prefix it alone has."
  (let ((sorted (sort (copy-sequence names) #'string<))
        prev
        out)
    (while sorted
      (let* ((name (car sorted))
             (next (cadr sorted))
             (enough (1+ (max (if prev (yrc--common-prefix prev name) 0)
                              (if next (yrc--common-prefix name next) 0)))))
        (push (cons name (substring name 0 (min enough (length name)))) out)
        (setq prev name
              sorted (cdr sorted))))
    out))

(defun yrc--nearest-head (name others)
  "Return how many characters NAME shares with the closest of OTHERS."
  (let ((head 0))
    (dolist (other others head)
      (setq head (max head (yrc--common-prefix name other))))))

(defun yrc--distinct-labels (labels plain)
  "Return LABELS with a repeat of an earlier label taken from PLAIN."
  (let ((seen (make-hash-table :test #'equal))
        out)
    (dolist (pair labels (nreverse out))
      (if (gethash (cdr pair) seen)
          (push (cons (car pair) (cdr (assoc (car pair) plain))) out)
        (puthash (cdr pair) t seen)
        (push pair out)))))

(defun yrc--tight-label (name head)
  "Return NAME cut down around HEAD, the characters it shares with a neighbour.
That is its first character, a dash, and the word where they differ up
to the first letter that does: next to emb, emb-diag is e-d, and next to
emb-dev it is e-di.  A letter from inside a word would be a puzzle.
A name that is all head, the one the others are built on, is its first
character.  Return nil when they differ in the first word, where a
plain prefix says it better."
  (if (= head (length name))
      (substring name 0 1)
    (when-let* ((at (string-match "[^-_.]" name head))
                (sep (string-match-p "[-_.][^-_.]*\\'" (substring name 0 at))))
      (concat (substring name 0 1) "-" (substring name (1+ sep) (1+ at))))))

(defun yrc--shorten-group (names)
  "Return an alist of each of NAMES to the shortest way to tell it apart.
A name that shares a long head with its closest neighbour drops the
middle (see `yrc--tight-label'): emacsconf-dev and emacsconf-gen become
e-d and e-g, and emacsconf itself e.  Otherwise a name is the shortest
prefix no other has."
  (let* ((names (sort (delete-dups names) #'string<))
         (plain (yrc--abbreviate names))
         (labels
          (yrc--distinct-labels
           (mapcar (lambda (name)
                     (let* ((head (yrc--nearest-head
                                   name (delete name (copy-sequence names))))
                            (tight (and (> head 0) (yrc--tight-label name head)))
                            (fallback (cdr (assoc name plain))))
                       (cons name (if (and tight (< (length tight) (length fallback)))
                                      tight
                                    fallback))))
                   names)
           plain)))
    (if (= (length (delete-dups (mapcar #'cdr labels))) (length names))
        labels
      plain)))

(defun yrc--network-labels ()
  "Return an alist of each network's name to the shortest name it alone can have."
  (let (names)
    (when yrc--connection
      (maphash (lambda (_id net) (push (alist-get 'name net) names))
               (yrc--connection-networks yrc--connection)))
    (yrc--shorten-group (delq nil names))))

(defun yrc--activity-labels ()
  "Return an alist of every yrc buffer to the shortest name it can have.
Each kind is shortened among its own names, and a name that is on more
than one network gets that network in front of it."
  (let ((groups (make-hash-table :test #'equal))
        (counts (make-hash-table :test #'equal))
        (nets (yrc--network-labels))
        labels)
    (dolist (buf (yrc--all-buffers))
      (when (buffer-live-p buf)
        (let* ((parts (yrc--activity-parts buf))
               (marker (car parts))
               (body (cdr parts))
               (key (cons marker body)))
          (puthash key (1+ (gethash key counts 0)) counts)
          (puthash marker (cons (list buf key body) (gethash marker groups))
                   groups))))
    (maphash
     (lambda (marker group)
       (let ((short (yrc--shorten-group (mapcar (lambda (e) (nth 2 e)) group))))
         (dolist (entry group)
           (let* ((buf (nth 0 entry))
                  (key (nth 1 entry))
                  (body (nth 2 entry))
                  (net (and (> (gethash key counts) 1)
                            (cdr (assoc (yrc--network-name buf) nets)))))
             (push (cons buf (concat net (and net "/") marker
                                     (cdr (assoc body short))))
                   labels)))))
     groups)
    labels))

(defun yrc--ignored-p (buf)
  "Non-nil when activity in BUF is ignored."
  (equal (buffer-local-value 'yrc--notify buf) "none"))

(defun yrc--activity-buffers ()
  "Return yrc buffers with unread messages, newest first.
Newest is the one that started waiting last: further messages in a
buffer that is already listed do not move it.  A killed buffer is not
one of them: killing it dismisses it.  Nor is one whose activity is
ignored, see `yrc-toggle-activity'."
  (sort (seq-filter (lambda (buf)
                      (and (buffer-live-p buf)
                           (> (buffer-local-value 'yrc--unread buf) 0)
                           (not (yrc--ignored-p buf))))
                    (yrc--all-buffers))
        (lambda (a b)
          (let ((a-since (yrc--since-waiting (buffer-local-value 'yrc--id a)))
                (b-since (yrc--since-waiting (buffer-local-value 'yrc--id b))))
            (if (= a-since b-since)
                (string< (yrc--activity-name a) (yrc--activity-name b))
              (> a-since b-since))))))

(defun yrc--update-activity-string ()
  "Rebuild `yrc--activity-string' from every buffer's unread count.
While yrc is not connected to the server, it says so first."
  (setq yrc--activity-string
        (concat
         (yrc--connection-label)
         (let* ((labels (yrc--activity-labels))
               (names (mapcar (lambda (buf)
                                (let ((name (or (cdr (assq buf labels))
                                                (yrc--activity-name buf))))
                                  (if (> (buffer-local-value 'yrc--highlights buf) 0)
                                      (propertize name 'face 'yrc-activity-highlight-face)
                                    name)))
                              (yrc--activity-buffers))))
           (if names (concat " [" (mapconcat #'identity names ",") "]") ""))))
  (force-mode-line-update t))

(defun yrc--connection-label ()
  "Return what the mode line says about the connection: nothing when live."
  (let ((c yrc--connection))
    (cond ((or (not c) (and (yrc--connection-connected c)
                            (yrc--connection-ready c)))
           "")
          ((yrc--connection-was-ready c) " [yrc: reconnecting…]")
          (t " [yrc: connecting…]"))))

(defun yrc--forget-activity ()
  "Take this buffer off the list of buffers with unread messages.
The buffer is not gone yet, so wait for it to be."
  (run-at-time 0 nil #'yrc--update-activity-string))

(defun yrc--show-buffer (buf)
  "Select BUF in the selected window and make sure its history is on the way.
Switching buffers keeps the current window rather than splitting the
frame, which `pop-to-buffer' may do."
  (with-current-buffer buf
    (yrc--ensure-history)
    (goto-char (point-max)))
  (pop-to-buffer-same-window buf))

(defconst yrc--nick-chars "-A-Za-z0-9_][\\`^{}|~@+."
  "Characters that can be part of a nick.")

(defconst yrc--nick-byte-regexp "[][[:alnum:]_\\`^{}|-]"
  "Regexp matching one character that can be part of a nick.
This is the server's idea of a nick byte, which decides whether a mention
of our nick is a mention or just part of a longer word.")

;;; Drawing

(defun yrc--stamp (ms)
  "Return the time to show for a message at MS unix milliseconds."
  (format-time-string "%b %d %H:%M:%S"
                      (if ms (seconds-to-time (/ ms 1000.0)) (current-time))))

(defun yrc--clean (text)
  "Return TEXT with line breaks turned into spaces."
  (string-trim (replace-regexp-in-string "[\r\n]+" " " text)))

(defun yrc--mirc-color (n)
  "Return the color string for mIRC color number N, or nil."
  (and n (< n (length yrc-mirc-colors)) (aref yrc-mirc-colors n)))

(defun yrc--mirc-face (bold italic underline strike mono reverse fg bg)
  "Return a face spec for the active mIRC formatting attributes."
  (let (attrs)
    (when fg
      (let ((color (yrc--mirc-color fg)))
        (when color (setq attrs (append attrs (list :foreground color))))))
    (when bg
      (let ((color (yrc--mirc-color bg)))
        (when color (setq attrs (append attrs (list :background color))))))
    (when bold (setq attrs (append attrs '(:weight bold))))
    (when italic (setq attrs (append attrs '(:slant italic))))
    (when underline (setq attrs (append attrs '(:underline t))))
    (when strike (setq attrs (append attrs '(:strike-through t))))
    (when mono (setq attrs (append attrs '(:family "monospace"))))
    (when reverse (setq attrs (append attrs '(:inverse-video t))))
    attrs))

(defun yrc--mirc-digits (string i)
  "Return (NUMBER . NEXT) for up to two digits in STRING at I.
NUMBER is nil when there are no digits at I."
  (let ((start i))
    (while (and (< (- i start) 2)
                (< i (length string))
                (let ((c (aref string i)))
                  (and (>= c ?0) (<= c ?9))))
      (setq i (1+ i)))
    (cons (unless (= i start)
            (string-to-number (substring string start i)))
          i)))

(defun yrc--mirc-apply (string)
  "Return STRING with mIRC formatting codes turned into faces."
  (let ((i 0)
        (start 0)
        (len (length string))
        (bold nil) (italic nil) (underline nil) (strike nil)
        (mono nil) (reverse nil) (fg nil) (bg nil)
        (out nil))
    (cl-flet ((emit (end)
                (when (< start end)
                  (let ((piece (substring string start end))
                        (face (yrc--mirc-face bold italic underline strike mono reverse fg bg)))
                    (push (if face (propertize piece 'face face) piece) out)))))
      (while (< i len)
        (let ((c (aref string i)))
          (cond
           ((= c 2) (emit i) (setq bold (not bold)) (setq i (1+ i)) (setq start i))
           ((= c 3)
            (emit i)
            (let* ((fg-res (yrc--mirc-digits string (1+ i)))
                   (fg* (car fg-res))
                   (j (cdr fg-res))
                   (has-comma nil)
                   (bg* nil))
              (when (and (< j len) (= (aref string j) ?,))
                (setq has-comma t)
                (let ((bg-res (yrc--mirc-digits string (1+ j))))
                  (setq bg* (car bg-res) j (cdr bg-res))))
              (if (and (null fg*) (not has-comma))
                  (setq fg nil bg nil)
                (setq fg (and fg* (/= fg* 99) fg*)
                      bg (and has-comma bg* (/= bg* 99) bg*)))
              (setq i j start j)))
           ((= c 15)
            (emit i)
            (setq bold nil italic nil underline nil strike nil
                  mono nil reverse nil fg nil bg nil)
            (setq i (1+ i) start i))
           ((= c 17) (emit i) (setq mono (not mono)) (setq i (1+ i)) (setq start i))
           ((= c 22) (emit i) (setq reverse (not reverse)) (setq i (1+ i)) (setq start i))
           ((= c 29) (emit i) (setq italic (not italic)) (setq i (1+ i)) (setq start i))
           ((= c 30) (emit i) (setq strike (not strike)) (setq i (1+ i)) (setq start i))
           ((= c 31) (emit i) (setq underline (not underline)) (setq i (1+ i)) (setq start i))
           (t (setq i (1+ i))))))
      (emit len)
      (apply #'concat (nreverse out)))))

(defun yrc--paren (text)
  "Return TEXT in parentheses, or an empty string."
  (if (string-empty-p text) "" (format " (%s)" text)))

(defun yrc--dim (text)
  "Return TEXT in the dim face used for channel chatter."
  (propertize text 'face 'yrc-system-face))

(defun yrc--fnv1a32 (string)
  "Return the 32-bit FNV-1a hash of STRING's UTF-8 bytes."
  (let ((bytes (encode-coding-string string 'utf-8))
        (hash #x811c9dc5)
        (i 0))
    (while (< i (length bytes))
      (setq hash (logand #xffffffff
                         (* (logxor hash (aref bytes i)) #x01000193))
            i (1+ i)))
    hash))

(defun yrc--nick-color-index (nick)
  "Return the index in `yrc-nick-colors' for NICK.
The hash is the same one the CLI client uses, so a nick gets the same
hue in both clients."
  (mod (yrc--fnv1a32 (downcase nick)) (length yrc-nick-colors)))

(defun yrc--nick-face (nick)
  "Return the face for NICK, with its own color."
  (list :inherit 'yrc-nick-face
        :foreground (aref yrc-nick-colors (yrc--nick-color-index nick))))

(defun yrc--nick (kind nick self)
  "Return NICK, rendered for a message of KIND, in the face for SELF."
  (let ((face (if self 'yrc-my-nick-face (yrc--nick-face nick))))
    (pcase kind
      ("privmsg" (concat "<" (propertize (format "%s" nick) 'face face) ">"))
      ("action" (concat "* " (propertize (format "%s" nick) 'face face)))
      (_ (propertize (format "-%s-" nick) 'face face)))))

(defun yrc--event-body (ev)
  "Return the line for event EV, without its timestamp."
  (let* ((kind (alist-get 'kind ev))
         (nick (or (alist-get 'nick ev) ""))
         (self (eq (alist-get 'self ev) t))
         (text (yrc--mirc-apply (yrc--clean (or (alist-get 'text ev) ""))))
         (data (alist-get 'data ev)))
    (pcase kind
      ((or "privmsg" "notice" "action")
       (concat (yrc--nick kind nick self) " " text))
      ("join" (yrc--dim (concat "→ " nick " joined")))
      ("part" (yrc--dim (concat "← " nick " left" (yrc--paren text))))
      ("quit" (yrc--dim (concat "← " nick " quit" (yrc--paren text))))
      ("kick" (yrc--dim (concat "← " (or (alist-get 'target data) "?")
                                " was kicked by " nick (yrc--paren text))))
      ("nick" (yrc--dim (concat nick " is now " (or (alist-get 'new_nick data) "?"))))
      ("topic" (yrc--dim (concat nick " set the topic: " text)))
      ("mode" (yrc--dim (concat nick " sets mode " text)))
      ("status" (yrc--dim text))
      ("error" (propertize text 'face 'yrc-error-face))
      (_ (yrc--dim (string-trim (concat nick " " text)))))))

(defun yrc--nick-byte-p (char)
  "Return non-nil when CHAR can be part of a nick, as the server counts."
  (and char
       (let ((case-fold-search nil))
         (string-match-p yrc--nick-byte-regexp (char-to-string char)))))

(defun yrc--highlight-mentions (string)
  "Highlight each mention of our nick in STRING.
The rest of the line is left alone; a private message that never says our
nick has nothing to highlight.  Return non-nil when STRING mentions us."
  (let ((nick (yrc--my-nick))
        (case-fold-search t)
        (start 0)
        found)
    (when (and nick (not (string-empty-p nick)))
      (while (string-match (regexp-quote nick) string start)
        (let ((beg (match-beginning 0))
              (end (match-end 0)))
          (when (and (or (= beg 0)
                         (not (yrc--nick-byte-p (aref string (1- beg)))))
                     (or (= end (length string))
                         (not (yrc--nick-byte-p (aref string end)))))
            (add-face-text-property beg end 'yrc-nick-in-message t string)
            (setq found t))
          (setq start end))))
    found))

(defun yrc--markup-urls (string)
  "Make each link in STRING a button that opens it."
  (let ((start 0))
    (while (string-match browse-url-button-regexp string start)
      (let* ((beg (match-beginning 0))
             (end (match-end 0))
             (url (substring-no-properties string beg end)))
        ;; The properties `make-text-button' would add, which it can't do
        ;; to part of a string.  The face is added, not set, so a
        ;; highlighted mention keeps its face too.
        (add-text-properties beg end
                             (list 'button t
                                   'category (button-category-symbol 'button)
                                   'follow-link t
                                   'help-echo url
                                   'yrc-url url
                                   'action (lambda (button)
                                             (browse-url-button-open-url
                                              (button-get button 'yrc-url))))
                             string)
        (add-face-text-property beg end 'yrc-url-face nil string)
        (setq start end)))
    string))

(defun yrc--format-event (ev)
  "Return the line to insert for the server event EV, with faces."
  (let* ((body (yrc--event-body ev))
         ;; Highlight the mention in BODY before it is copied into LINE.
         (mentioned (and (eq (alist-get 'highlight ev) t)
                         (yrc--highlight-mentions body)))
         (body (yrc--markup-urls body))
         (line (concat (propertize (concat (yrc--stamp (alist-get 'time ev)) " ")
                                   'face 'yrc-timestamp-face)
                       body)))
    (when mentioned
      (add-face-text-property 0 (length line)
                              'yrc-nick-in-message-full-line t line))
    line))

(defun yrc--protect (string)
  "Make STRING uneditable log text.
The `read-only' property is front-sticky so inserting before the first
character of the buffer is refused too, and rear-sticky so inserting at
the end of the text is refused as well."
  (propertize string 'read-only t 'front-sticky '(read-only)))

(defun yrc--insert-prompt ()
  "Insert the prompt and the markers that keep track of the input."
  (let ((inhibit-read-only t))
    (goto-char (point-max))
    (let ((prompt (yrc--protect yrc-prompt)))
      ;; Only the last character lets text be inserted after it, where the
      ;; input goes; the prompt itself stays read-only.
      (when (> (length prompt) 0)
        (put-text-property (1- (length prompt)) (length prompt)
                           'rear-nonsticky t prompt))
      (insert prompt))
    (set-marker yrc--prompt-start (line-beginning-position))
    (set-marker yrc--input-start (point))))

(defun yrc--insert-line (string)
  "Insert STRING at the end of the log, above the prompt."
  (let ((inhibit-read-only t))
    (save-excursion
      (goto-char (marker-position yrc--prompt-start))
      (insert (yrc--protect (concat string "\n"))))
    (set-buffer-modified-p nil)))

(defun yrc--insert-event (ev)
  "Insert the live event EV, unless it is already shown."
  (let ((id (alist-get 'id ev)))
    (unless (and yrc--last-id (<= id yrc--last-id))
      (setq yrc--first-id (if yrc--first-id (min yrc--first-id id) id)
            yrc--last-id (max id (or yrc--last-id 0)))
      (yrc--insert-line (yrc--format-event ev))
      (yrc--record-activity (list ev))
      (yrc--note-seen id))))

(defun yrc--prepend-events (events)
  "Insert EVENTS, which are older than anything shown, at the top of the log."
  (let ((older (if yrc--first-id
                   (cl-remove-if-not (lambda (ev) (< (alist-get 'id ev) yrc--first-id))
                                     events)
                 events)))
    (when older
      (setq yrc--first-id (alist-get 'id (car older))
            yrc--last-id (max (or yrc--last-id 0)
                              (alist-get 'id (car (last older)))))
      (let ((inhibit-read-only t)
            (text (mapconcat (lambda (ev) (concat (yrc--format-event ev) "\n"))
                             older "")))
        (save-excursion
          (goto-char (marker-position yrc--log-start))
          (insert (yrc--protect text)))
        (yrc--record-activity older)
        (set-buffer-modified-p nil)))))

(defun yrc--clear-log ()
  "Throw away everything above the prompt."
  (let ((inhibit-read-only t))
    (delete-region (marker-position yrc--log-start)
                   (marker-position yrc--prompt-start))
    (set-buffer-modified-p nil)))

(defun yrc--seen-p ()
  "Non-nil when a window on a visible frame shows this buffer's newest lines.
That is a window whose point is on the input line: one that follows new
messages, rather than one scrolled up into the log."
  (and yrc--prompt-start
       (seq-some (lambda (win)
                   (>= (window-point win) (marker-position yrc--prompt-start)))
                 (get-buffer-window-list nil 'nomini 'visible))))

(defun yrc--note-seen (id)
  "Tell the server we've seen up to ID, if this buffer's end is on screen."
  (when (and id
             (yrc--seen-p)
             (> id (or yrc--marked-id 0)))
    (setq yrc--marked-id id)
    (yrc--request "mark_read" (list (cons 'buffer yrc--id)
                                    (cons 'event_id id)))))

(defun yrc--ensure-history ()
  "Fetch this buffer's recent messages the first time it is shown."
  (when (and yrc--connection yrc--id
             (not yrc--history-loaded) (not yrc--history-pending))
    (setq yrc--history-pending t)
    (let ((buf (current-buffer)))
      (yrc--request
       "history"
       (list (cons 'buffer yrc--id) (cons 'limit yrc-history-limit))
       (lambda (events err)
         (when (buffer-live-p buf)
           (with-current-buffer buf
             (setq yrc--history-pending nil
                   yrc--history-loaded t)
             (if err
                 (message "yrc: %s" err)
               (yrc--prepend-events (yrc--list events))
               (yrc--note-seen yrc--last-id)))))))))

;;; Input

(defun yrc-beginning-of-line ()
  "Move to the start of the text you are writing, just after the prompt.
In the log above the prompt, this is the ordinary beginning of the line."
  (interactive)
  (if (and yrc--prompt-start
           (>= (point) (marker-position yrc--prompt-start)))
      (goto-char (marker-position yrc--input-start))
    (move-beginning-of-line nil)))

(defun yrc--my-nick ()
  "Return this buffer's network's nick, or nil if we do not know it."
  (when yrc--connection
    (let ((net (gethash yrc--network-id (yrc--connection-networks yrc--connection))))
      (alist-get 'nick net))))

(defun yrc--nicks ()
  "Return the nicks to complete from in this buffer, but not our own."
  (let ((me (yrc--my-nick))
        (nicks (cond ((equal yrc--kind "channel") yrc--members)
                     ((equal yrc--kind "query") (list yrc--target))
                     (t nil))))
    (if me
        (seq-remove (lambda (nick) (equal (downcase nick) (downcase me))) nicks)
      nicks)))

(defun yrc--nick-activity (nick)
  "Return the id of NICK's last message in this buffer, or 0."
  (if yrc--activity (gethash (downcase nick) yrc--activity 0) 0))

(defun yrc--nick-before-p (a b)
  "Return non-nil when nick A should complete before nick B.
Whoever spoke last comes first; the rest go alphabetically."
  (let ((a-time (yrc--nick-activity a))
        (b-time (yrc--nick-activity b)))
    (if (= a-time b-time)
        (string-lessp a b)
      (> a-time b-time))))

(defun yrc--nick-candidates (prefix)
  "Return the nicks in this buffer that start with PREFIX.
Those who spoke last come first."
  (sort (seq-filter (lambda (nick) (string-prefix-p prefix nick t))
                    (delete-dups (copy-sequence (yrc--nicks))))
        #'yrc--nick-before-p))

(defun yrc--record-activity (events)
  "Remember when each nick in EVENTS last spoke, for completion order."
  (dolist (ev events)
    (let ((nick (alist-get 'nick ev)))
      (when (and nick
                 (member (alist-get 'kind ev) '("privmsg" "action" "notice"))
                 (not (eq (alist-get 'self ev) t)))
        (unless yrc--activity
          (setq yrc--activity (make-hash-table :test #'equal)))
        (let ((key (downcase nick))
              (id (or (alist-get 'id ev) 0)))
          (puthash key (max id (gethash key yrc--activity 0)) yrc--activity))))))

(cl-defstruct (yrc--nick-completion (:constructor yrc--make-nick-completion))
  beg end                                 ; markers around the nick in the input
  candidates index nick)

(defun yrc--cycling-p ()
  "Non-nil when point is right after the nick we just completed."
  (when-let ((state yrc--completion))
    (let ((beg (marker-position (yrc--nick-completion-beg state)))
          (end (marker-position (yrc--nick-completion-end state))))
      (and beg end
           (equal (buffer-substring-no-properties
                   beg end)
                  (yrc--nick-completion-nick state))
           (or (= (point) end)
               (and (= (point) (+ end 2))
                    (equal (buffer-substring-no-properties end (point)) ": ")))))))

(defun yrc--show-nick (beg end candidates index)
  "Replace BEG to END with candidate INDEX from CANDIDATES.
Add \": \" when the nick starts the line."
  (let* ((index (mod index (length candidates)))
         (nick (nth index candidates))
         (inhibit-read-only t))
    (delete-region beg end)
    (goto-char beg)
    (insert nick)
    (setq yrc--completion
          (yrc--make-nick-completion
           :beg (copy-marker beg)
           :end (copy-marker (+ beg (length nick)))
           :candidates candidates
           :index index
           :nick nick))
    ;; Leave point after the ": " that is already there, or is due.
    (if (looking-at ": ")
        (goto-char (match-end 0))
      (when (and (= beg (marker-position yrc--input-start))
                 (= (point) (point-max)))
        (insert ": ")))))

(defun yrc-complete-nick ()
  "Complete the nick before point from the nicks in this buffer.
Press TAB again to cycle through the nicks that match."
  (interactive)
  (unless (derived-mode-p 'yrc-mode)
    (user-error "Not a yrc buffer"))
  (if (yrc--cycling-p)
      (let ((state yrc--completion))
        (yrc--show-nick (marker-position (yrc--nick-completion-beg state))
                        (marker-position (yrc--nick-completion-end state))
                        (yrc--nick-completion-candidates state)
                        (1+ (yrc--nick-completion-index state))))
    (let ((limit (marker-position yrc--input-start))
          (end (point)))
      (unless (and limit (>= end limit))
        (user-error "TAB completes nicks in the input line"))
      (let* ((beg (save-excursion
                    (skip-chars-backward yrc--nick-chars limit)
                    (point)))
             (word (buffer-substring-no-properties beg end))
             (candidates (yrc--nick-candidates word)))
        (unless candidates
          (user-error "No nick here matches %s" word))
        (yrc--show-nick beg end candidates 0)))))

(defun yrc--after-nick (candidate status)
  "Follow a nick completed at the start of the line with \": \".
CANDIDATE is what was completed to, and STATUS how it finished."
  (when (and (memq status '(finished sole exact))
             (= (point) (point-max))
             (= (- (point) (length candidate))
                (marker-position yrc--input-start)))
    (insert ": ")
    (setq yrc--just-completed t)))

(defun yrc--completion-at-point ()
  "Complete the nick before point, for `completion-at-point-functions'.
Returns nil outside the input, or when no nick in this buffer matches."
  (let ((limit (marker-position yrc--input-start))
        (end (point)))
    (when (and limit (>= end limit))
      (save-excursion
        (skip-chars-backward yrc--nick-chars limit)
        (let ((beg (point)))
          (when-let ((candidates
                      (yrc--nick-candidates
                       (buffer-substring-no-properties beg end))))
            (list beg end candidates
                  :exit-function #'yrc--after-nick)))))))

(defun yrc--forget-completion (beg &rest _)
  "Stop ignoring RET once the input is edited again.
An edit before BEG, such as a new line in the log, does not count."
  (when (and yrc--just-completed
             (>= beg (marker-position yrc--input-start)))
    (setq yrc--just-completed nil)))

(defun yrc--input-text ()
  "Return the text at the prompt."
  (string-trim (buffer-substring-no-properties
                (marker-position yrc--input-start) (point-max))))

(defun yrc--clear-input ()
  "Delete the text at the prompt."
  (let ((inhibit-read-only t))
    (delete-region (marker-position yrc--input-start) (point-max))
    (goto-char (point-max))))

(defun yrc--push-input (text)
  "Remember TEXT as the newest line sent from this buffer."
  (setq yrc--input-history (seq-take (cons text yrc--input-history) 100)
        yrc--history-index nil))

(defun yrc-previous-input ()
  "Replace the input with the line sent before."
  (interactive)
  (when yrc--input-history
    (setq yrc--history-index
          (min (1+ (or yrc--history-index 0)) (length yrc--input-history)))
    (yrc--replace-input (nth (1- yrc--history-index) yrc--input-history))))

(defun yrc-next-input ()
  "Replace the input with the line sent after the one recalled."
  (interactive)
  (when yrc--history-index
    (if (<= yrc--history-index 1)
        (progn (setq yrc--history-index nil)
               (yrc--replace-input ""))
      (setq yrc--history-index (1- yrc--history-index))
      (yrc--replace-input (nth (1- yrc--history-index) yrc--input-history)))))

(defun yrc--replace-input (text)
  "Replace the text at the prompt with TEXT."
  (yrc--clear-input)
  (let ((inhibit-read-only t))
    (insert text)))

(defun yrc-send-input ()
  "Send the text at the end of this yrc buffer, or run the /command on it."
  (interactive)
  (unless (derived-mode-p 'yrc-mode)
    (user-error "Not a yrc buffer"))
  ;; A completion framework may re-dispatch the RET that picked a nick, so
  ;; that the same key also lands here.  Keep editing instead of sending.
  (unless yrc--just-completed
    (yrc--send-current-input))
  (setq yrc--just-completed nil))

(defun yrc--send-current-input ()
  "Send what is at the prompt, or run the /command on it."
  (let ((text (yrc--input-text)))
    (yrc--clear-input)
    (cond
     ((string-empty-p text))
     ((string-prefix-p "//" text)
      (yrc--push-input text)
      (yrc--send-line (substring text 1)))
     ((string-prefix-p "/me " text)
      (yrc--push-input text)
      (yrc--send-line (substring text 4) 'action))
     ((string-match "\\`/join\\(?: +\\(.*\\)\\)?\\'" text)
      (let ((channel (string-trim (or (match-string 1 text) ""))))
        (if (string-empty-p channel)
            (call-interactively #'yrc-join)
          (yrc-join channel))))
     ((string-match "\\`/part\\(?: +\\(.*\\)\\)?\\'" text)
      (yrc-part (or (match-string 1 text) "")))
     ((string-match "\\`/msg +\\([^ ]+\\) +\\(.+\\)\\'" text)
      (yrc--send-to (match-string 1 text) (match-string 2 text)))
     ((string-prefix-p "/" text)
      (message "yrc: unknown command (%s); there is /me, /join, /part and /msg, and // for a literal /"
               (car (split-string text " "))))
     (t
      (yrc--push-input text)
      (yrc--send-line text)))))

(defun yrc--send-line (text &optional action)
  "Send TEXT to this buffer, as an action if ACTION."
  (unless (derived-mode-p 'yrc-mode)
    (user-error "Not a yrc buffer"))
  (when (equal yrc--kind "server")
    (user-error "This is the server buffer; talk in a channel or a chat"))
  (yrc--request "send" (append (list (cons 'buffer yrc--id) (cons 'text text))
                               (when action (list (cons 'action t))))))

(defun yrc--send-to (nick text)
  "Send TEXT to NICK, opening a chat with them."
  (yrc--request "send" (list (cons 'network yrc--network-id)
                             (cons 'target nick)
                             (cons 'text text))))

(defun yrc--network-by-name (name)
  "Return the id of the network called NAME, or nil."
  (let ((wanted (downcase name))
        found)
    (maphash (lambda (id net)
               (when (and (not found)
                          (equal wanted (downcase (or (alist-get 'name net) ""))))
                 (setq found id)))
             (yrc--connection-networks yrc--connection))
    found))

(defun yrc--join-args (target default-network)
  "Return (NETWORK . CHANNEL) for the join target TARGET.
TARGET is \"#emb\", \"emb\" for #emb, or \"libera/#emb\" to join on the
network called libera instead of DEFAULT-NETWORK."
  (let ((chan target)
        (net default-network))
    (when (string-match "\\`\\([^/]+\\)/\\(.+\\)\\'" target)
      (if-let ((id (yrc--network-by-name (match-string 1 target))))
          (setq net id
                chan (match-string 2 target))
        (setq chan target)))
    (when (string-prefix-p "@" chan)
      (user-error "%s is a nick; talk to them with /msg %s"
                  (substring chan 1) (substring chan 1)))
    (unless (or (string-prefix-p "#" chan) (string-prefix-p "&" chan))
      (setq chan (concat "#" chan)))
    (when (member chan '("#" "&"))
      (user-error "No channel to join"))
    (cons net chan)))

(defun yrc--network ()
  "The network id of this buffer, or one the user picks."
  (or (and (derived-mode-p 'yrc-mode) yrc--network-id)
      (let (nets)
        (maphash (lambda (id net) (push (cons (alist-get 'name net) id) nets))
                 (yrc--connection-networks yrc--connection))
        (or (cdr (assoc (completing-read "Network: " (mapcar #'car nets) nil t)
                        nets))
            (user-error "No network")))))

;;; Major mode and commands

(defvar yrc-mode-map
  (let ((map (make-sparse-keymap)))
    (define-key map (kbd "RET") #'yrc-send-input)
    (define-key map (kbd "C-a") #'yrc-beginning-of-line)
    (define-key map (kbd "TAB") #'yrc-complete-nick)
    (define-key map (kbd "C-c C-b") #'yrc-browse-url)
    (define-key map (kbd "C-c C-j") #'yrc-join)
    (define-key map (kbd "C-c C-p") #'yrc-part)
    (define-key map (kbd "C-c C-n") #'yrc-names)
    (define-key map (kbd "C-c C-t") #'yrc-toggle-activity)
    (define-key map (kbd "C-c C-q") #'yrc-disconnect)
    (define-key map (kbd "M-p") #'yrc-previous-input)
    (define-key map (kbd "M-n") #'yrc-next-input)
    map)
  "Keymap for `yrc-mode'.")

(defvar yrc-track-minor-mode-map
  (let ((map (make-sparse-keymap)))
    (define-key map (kbd "C-c C-SPC") #'yrc-next-activity-buffer)
    (define-key map (kbd "C-c C-@") #'yrc-next-activity-buffer)
    map)
  "Keymap for `yrc-track-minor-mode'.")

(define-minor-mode yrc-track-minor-mode
  "Visit the next buffer with unread messages from any buffer.
This is a global minor mode, so the keys work everywhere; yrc turns it
on when it loads."
  :global t
  :lighter nil
  :keymap yrc-track-minor-mode-map)

(yrc-track-minor-mode 1)

(define-derived-mode yrc-mode text-mode "yrc"
  "Major mode for talking to the yrc server.

\\{yrc-mode-map}"
  (setq-local yrc--activity (make-hash-table :test #'equal)
              yrc--log-start (copy-marker (point-min) nil)
              yrc--prompt-start (copy-marker (point-max) t)
              yrc--input-start (copy-marker (point-max) nil)
              yrc--marked-id 0
              yrc--unread 0
              yrc--highlights 0
              kill-buffer-query-functions nil)
  (visual-line-mode 1)
  (add-hook 'completion-at-point-functions #'yrc--completion-at-point nil t)
  (add-hook 'after-change-functions #'yrc--forget-completion nil t)
  (add-hook 'kill-buffer-hook #'yrc--forget-activity nil t)
  (yrc--insert-prompt))

(defun yrc-disconnect ()
  "Disconnect from the yrc server and kill the yrc buffers.
IRC stays connected: the server keeps that, and the history."
  (interactive)
  (if (not yrc--connection)
      (message "yrc: not connected")
    (let ((c yrc--connection)
          (bufs (yrc--all-buffers)))
      (setf (yrc--connection-closing c) t)
      (yrc--stop-pinging c)
      (yrc--stop-dial-timer c)
      (when-let ((ws (yrc--connection-ws c)))
        (ignore-errors (websocket-close ws)))
      (remove-hook 'window-buffer-change-functions #'yrc--window-buffer-change)
      (remove-hook 'post-command-hook #'yrc--mark-visible)
      (setq yrc--connection nil
            yrc--jump nil)
      (dolist (buf bufs)
        (when (buffer-live-p buf)
          (kill-buffer buf)))
      (yrc--update-activity-string)
      (message "yrc: disconnected"))))

(defun yrc--token ()
  "Return the token to use, asking for it if it is not set anywhere."
  (or yrc-token
      (let ((env (getenv "YRC_TOKEN")))
        (if (and env (not (string-empty-p env)))
            env
          (read-passwd "yrc token: ")))))

(defun yrc-connect (&optional url token)
  "Connect to the yrc server at URL with TOKEN.
It connects in the background and leaves the window alone: your channels
and chats arrive as buffers, and the mode line says while it is still
connecting.  Switch to one with \\[switch-to-buffer], or
\\[yrc-next-activity-buffer] for the next one with unread messages."
  (interactive)
  (when yrc--connection
    (user-error "Already connected; M-x yrc-disconnect first"))
  (let* ((url (or url (read-string (format "yrc URL (%s): " yrc-url) nil nil yrc-url)))
         (url (if (string-empty-p url) yrc-url url))
         (token (or token (yrc--token)))
         (c (yrc--new-connection url token)))
    (setq yrc--connection c)
    (condition-case err
        (progn
          (add-hook 'window-buffer-change-functions #'yrc--window-buffer-change)
          (add-hook 'post-command-hook #'yrc--mark-visible)
          (yrc--dial)
          (yrc--update-activity-string)
          (message "yrc: connecting to %s…" url))
      (error
       (setq yrc--connection nil)
       (remove-hook 'window-buffer-change-functions #'yrc--window-buffer-change)
       (remove-hook 'post-command-hook #'yrc--mark-visible)
       (signal (car err) (cdr err))))))

(defun yrc--window-buffer-change (frame)
  "Fetch history and mark read when a yrc buffer becomes visible in FRAME."
  (dolist (win (window-list frame 'nomini))
    (with-current-buffer (window-buffer win)
      (when (and (derived-mode-p 'yrc-mode) yrc--connection)
        (yrc--ensure-history)
        (yrc--note-seen yrc--last-id)))))

(defun yrc--mark-visible ()
  "Mark read each yrc buffer whose newest lines are on screen.
Run after every command, so scrolling back down to the bottom marks the
messages that arrived meanwhile."
  (when yrc--connection
    (dolist (buf (delete-dups (mapcar #'window-buffer
                                      (apply #'append
                                             (mapcar (lambda (f) (window-list f 'nomini))
                                                     (visible-frame-list))))))
      (with-current-buffer buf
        (when (derived-mode-p 'yrc-mode)
          (yrc--note-seen yrc--last-id))))))

(defun yrc--urls ()
  "Return the links in the buffer before point, the newest first."
  (let (urls)
    (save-excursion
      (let (match)
        (while (setq match (text-property-search-backward 'yrc-url nil nil t))
          (cl-pushnew (prop-match-value match) urls :test #'equal))))
    (nreverse urls)))

(defvar yrc--url-history nil
  "Links opened with `yrc-browse-url'.")

(defun yrc--in-order (candidates)
  "Return a completion table for CANDIDATES that keeps them in order.
Completion UIs otherwise sort by name or by what was picked before, so
a link opened once would rise above newer ones."
  (lambda (string pred action)
    (if (eq action 'metadata)
        '(metadata (display-sort-function . identity)
                   (cycle-sort-function . identity))
      (complete-with-action action candidates string pred))))

(defun yrc-browse-url (&optional arg)
  "Browse a link from this buffer, picked from those before point.
The newest is the default, so RET at the prompt opens the link just
posted.  ARG is passed to `browse-url', asking for a new window."
  (interactive "P")
  (let ((urls (yrc--urls)))
    (unless urls
      (user-error "No links in this buffer"))
    (browse-url (completing-read "Browse URL: " (yrc--in-order urls)
                                 nil nil nil 'yrc--url-history urls)
                arg)))

(defun yrc-next-activity-buffer ()
  "Visit the next yrc buffer with unread messages.
The next one is the first buffer in the activity list shown in the mode
line at the time you press the key, so a buffer that became unread since
you started the walk is visited too.  Press again for the next one; the
press after the last takes you back to the buffer you were in when you
started."
  (interactive)
  (unless yrc--connection
    (user-error "Not connected to the yrc server"))
  (let ((current (current-buffer)))
    (unless (and yrc--jump
                 (memq current (list (yrc--jump-last yrc--jump)
                                     (yrc--jump-origin yrc--jump))))
      (setq yrc--jump (yrc--make-jump :origin current)))
    (let ((next (seq-find (lambda (buf) (not (eq buf current)))
                          (yrc--activity-buffers))))
      (cond
       (next
        (setf (yrc--jump-last yrc--jump) next)
        (yrc--show-buffer next))
       ((yrc--jump-last yrc--jump)
        (let ((origin (yrc--jump-origin yrc--jump)))
          (setq yrc--jump nil)
          (if (buffer-live-p origin)
              (pop-to-buffer-same-window origin)
            (message "yrc: no unread messages"))))
       (t
        (setq yrc--jump nil)
        (user-error "No yrc buffers with unread messages"))))))

(defun yrc-join (channel)
  "Join CHANNEL on this buffer's network and switch to it.
CHANNEL is \"#emb\" or \"emb\" for #emb; \"libera/#emb\" joins on the
network called libera instead of this buffer's."
  (interactive
   (list (string-trim (read-string "Join channel: "))))
  (unless yrc--connection
    (user-error "Not connected to the yrc server"))
  (let* ((target (yrc--join-args channel (yrc--network)))
         (net (car target))
         (chan (cdr target)))
    (yrc--request
     "join" (list (cons 'network net) (cons 'channel chan))
     (lambda (view err)
       (cond (err (message "yrc: %s" err))
             ((listp view) (yrc--show-buffer (yrc--register-buffer view))))))))

(defun yrc-part (reason)
  "Part from this channel, with REASON if you give one."
  (interactive (list (string-trim (read-string "Part reason (optional): "))))
  (unless (and (derived-mode-p 'yrc-mode) (equal yrc--kind "channel"))
    (user-error "Not in a channel buffer"))
  (yrc--request "part" (append (list (cons 'buffer yrc--id))
                               (unless (string-empty-p reason)
                                 (list (cons 'text reason)))))
  (message "yrc: parted %s" yrc--target))

(defun yrc-names ()
  "Show the nicks of the people in this channel.
They go in the echo area, or in a buffer of their own when there are too
many to fit there."
  (interactive)
  (unless (and (derived-mode-p 'yrc-mode) (equal yrc--kind "channel"))
    (user-error "Not in a channel buffer"))
  (let* ((nicks (sort (copy-sequence yrc--members)
                      (lambda (a b) (string< (downcase a) (downcase b)))))
         (count (length nicks))
         (head (format "%d %s in %s" count (if (= count 1) "person" "people")
                       yrc--target))
         (line (if nicks (concat head ": " (string-join nicks " ")) head)))
    (if (<= (length line) (* 2 (frame-width)))
        (message "%s" line)
      (with-help-window (format "*yrc names %s*" yrc--target)
        (princ (concat head ":\n\n"))
        (dolist (nick nicks)
          (princ (concat nick "\n")))))))

(defun yrc-toggle-activity ()
  "Ignore activity in this buffer, or show it again if it is ignored.
An ignored buffer is left out of the activity list in the mode line and
skipped by \\[yrc-next-activity-buffer]; its own mode line says \"ignored\".
The setting is stored on the server, so it lasts across sessions and
applies to your other clients and to `yrc unread' too."
  (interactive)
  (unless (and (derived-mode-p 'yrc-mode) yrc--id)
    (user-error "Not a yrc buffer"))
  (let ((buf (current-buffer))
        (level (if (equal yrc--notify "none") "all" "none")))
    (yrc--request
     "set_notify" (list (cons 'buffer yrc--id) (cons 'notify level))
     (lambda (view err)
       (cond (err (message "yrc: %s" err))
             ((listp view)
              (let ((shown (yrc--register-buffer view)))
                (message "yrc: activity in %s is now %s"
                         (buffer-name (if (buffer-live-p shown) shown buf))
                         (if (equal (alist-get 'notify view) "none")
                             "ignored"
                           "shown")))))))))

(provide 'yrc)
;;; yrc.el ends here
