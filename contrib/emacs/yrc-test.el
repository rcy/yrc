;;; yrc-test.el --- Tests for yrc.el  -*- lexical-binding: t; -*-

;; Run with: make test-emacs

;;; Code:

(require 'ert)
(require 'yrc)

(defun yrc-test--short (&rest names)
  "Return the short labels for NAMES, in the order given."
  (let ((labels (yrc--shorten-group names)))
    (mapcar (lambda (name) (cdr (assoc name labels))) names)))

(ert-deftest yrc-test-shorten-group ()
  (dolist (case '((("emacs" "vim") ("e" "v"))
                  (("emacs" "emb") ("ema" "emb"))
                  ;; The name the others are built on is its first letter.
                  (("emacsconf" "emacsconf-dev" "emacsconf-gen") ("e" "e-d" "e-g"))
                  ;; Never a separator: this was e--.
                  (("emb" "emb-diag") ("e" "e-d"))
                  ;; The word where they differ, from its start.
                  (("emb" "emb-dev" "emb-diag") ("e" "e-de" "e-di"))
                  (("emb-dev" "emb-diag") ("e-de" "e-di"))
                  (("foo-bar-baz" "foo-bar-qux") ("f-b" "f-q"))
                  ;; Differing inside the first word: a plain prefix.
                  (("libera" "liberachat") ("l" "liberac"))
                  (("emacs" "emb-diag") ("ema" "emb"))
                  (("emb-dev" "emb-deva") ("e" "e-deva"))
                  (("solo") ("s"))))
    (should (equal (apply #'yrc-test--short (car case)) (cadr case)))))

(ert-deftest yrc-test-shorten-group-distinct ()
  ;; Whatever the names, no two get the same label.
  (dolist (names '(("a" "a-b" "a_b" "a.b")
                   ("x-y" "x_y")
                   ("emb" "emb-" "emb--")
                   ("ab-cd" "ab-ce" "ab-cd-e")))
    (let ((labels (mapcar #'cdr (yrc--shorten-group names))))
      (should (= (length (delete-dups labels)) (length names))))))

(ert-deftest yrc-test-tight-label ()
  (should (equal (yrc--tight-label "emb" 3) "e"))
  (should (equal (yrc--tight-label "emb-diag" 3) "e-d"))
  (should (equal (yrc--tight-label "emb-diag" 5) "e-di"))
  (should (equal (yrc--tight-label "emacsconf-gen" 10) "e-g"))
  (should (null (yrc--tight-label "liberachat" 6))))

(defmacro yrc-test--with-connection (&rest body)
  "Run BODY with a fresh connection that has no socket, then kill its buffers."
  (declare (indent 0))
  `(let ((yrc--connection (yrc--new-connection "ws://test" "tok"))
         (yrc--activity-string ""))
     (unwind-protect
         (progn ,@body)
       (dolist (buf (yrc--all-buffers))
         (when (buffer-live-p buf)
           (kill-buffer buf))))))

(defun yrc-test--view (id name unread &optional notify)
  "Return a channel view for ID called NAME with UNREAD messages.
With NOTIFY, the view carries that notify level."
  (append (list (cons 'id id) (cons 'network 1) (cons 'kind "channel")
                (cons 'name name) (cons 'unread unread))
          (when notify (list (cons 'notify notify)))))

(ert-deftest yrc-test-ignored-not-in-activity ()
  (yrc-test--with-connection
    (let ((a (yrc--register-buffer (yrc-test--view 1 "#a" 2 "all")))
          (b (yrc--register-buffer (yrc-test--view 2 "#b" 3 "none"))))
      (should (equal (yrc--activity-buffers) (list a)))
      (should (string-match-p "#a" yrc--activity-string))
      (should-not (string-match-p "#b" yrc--activity-string))
      (let ((line (with-current-buffer b (format "%s" mode-line-process))))
        (should (string-match-p "ignored" line))
        (should (string-match-p "3" line))))))

(ert-deftest yrc-test-notify-patch-unignores ()
  (yrc-test--with-connection
    (let ((a (yrc--register-buffer (yrc-test--view 1 "#a" 2 "all")))
          (b (yrc--register-buffer (yrc-test--view 2 "#b" 3 "none"))))
      (should (yrc--ignored-p b))
      (yrc--on-buffer (yrc-test--view 2 "#b" 3 "all"))
      (should (equal (buffer-local-value 'yrc--notify b) "all"))
      (should (equal (sort (mapcar #'buffer-name (yrc--activity-buffers)) #'string<)
                     (sort (mapcar #'buffer-name (list a b)) #'string<)))
      (should-not (string-match-p "ignored"
                                  (with-current-buffer b
                                    (format "%s" mode-line-process))))
      ;; A view without a notify level counts as "all".
      (yrc--on-buffer (yrc-test--view 2 "#b" 3))
      (should (equal (buffer-local-value 'yrc--notify b) "all")))))

(defun yrc-test--mirc-face (string pos)
  "Return the face property at POS in STRING."
  (get-text-property pos 'face string))

(ert-deftest yrc-test-mirc-colors ()
  (let ((s (yrc--mirc-apply "\C-c04red\C-c plain \C-c04,02both\C-o none \C-c12,34x")))
    (should (equal s "red plain both none x"))
    (should (equal (plist-get (yrc-test--mirc-face s 0) :foreground) "#ff0000"))
    (should-not (plist-get (yrc-test--mirc-face s 0) :background))
    (should-not (yrc-test--mirc-face s 4))
    (let ((face (yrc-test--mirc-face s 10)))
      (should (equal (plist-get face :foreground) "#ff0000"))
      (should (equal (plist-get face :background) "#00007f")))
    (should-not (yrc-test--mirc-face s 15))
    (let ((face (yrc-test--mirc-face s 20)))
      (should (equal (plist-get face :foreground) "#0000fc"))
      (should (equal (plist-get face :background) "#007474")))))

(ert-deftest yrc-test-mirc-color-resets ()
  (let ((s (yrc--mirc-apply "\C-c1a\C-c99b\C-cc")))
    (should (equal s "abc"))
    (should (equal (plist-get (yrc-test--mirc-face s 0) :foreground) "#000000"))
    (should-not (yrc-test--mirc-face s 1))
    (should-not (yrc-test--mirc-face s 2))))

(ert-deftest yrc-test-mirc-attributes ()
  (let ((s (yrc--mirc-apply "\C-bbold\C-b \x1dital\x1d \x1funder\x1f \x1estrike\x1e \C-qmono\C-q \C-vrev\C-v")))
    (should (equal s "bold ital under strike mono rev"))
    (should (eq (plist-get (yrc-test--mirc-face s 0) :weight) 'bold))
    (should-not (yrc-test--mirc-face s 4))
    (should (eq (plist-get (yrc-test--mirc-face s 5) :slant) 'italic))
    (should (eq (plist-get (yrc-test--mirc-face s 10) :underline) t))
    (should (eq (plist-get (yrc-test--mirc-face s 16) :strike-through) t))
    (should (equal (plist-get (yrc-test--mirc-face s 23) :family) "monospace"))
    (should (eq (plist-get (yrc-test--mirc-face s 28) :inverse-video) t))))

(ert-deftest yrc-test-mirc-color-and-attribute ()
  (let ((s (yrc--mirc-apply "\C-b\C-c04x\C-o y")))
    (should (equal s "x y"))
    (let ((face (yrc-test--mirc-face s 0)))
      (should (eq (plist-get face :weight) 'bold))
      (should (equal (plist-get face :foreground) "#ff0000")))
    (should-not (yrc-test--mirc-face s 2))))

(ert-deftest yrc-test-mirc-in-event ()
  (let ((body (yrc--event-body '((kind . "privmsg") (nick . "alice")
                                 (text . "\C-c04hi\C-c there")))))
    (should (equal body "<alice> hi there"))
    (should (equal (plist-get (get-text-property 8 'face body) :foreground) "#ff0000"))
    (should-not (get-text-property 11 'face body))))

(ert-deftest yrc-test-buffer-read-only-except-input ()
  (yrc-test--with-connection
    (let ((buf (yrc--create-buffer (yrc-test--view 1 "#a" 0))))
      (with-current-buffer buf
        (yrc--insert-line (yrc--format-event '((id . 1) (kind . "privmsg")
                                               (nick . "alice") (text . "hello")
                                               (time . 0))))
        ;; Everywhere in the log and prompt rejects insertion and deletion.
        (dolist (pos (number-sequence (point-min) (1- (point-max))))
          (goto-char pos)
          (should-error (insert "x") :type 'text-read-only)
          (goto-char pos)
          (should-error (delete-char 1) :type 'text-read-only))
        ;; The input after the prompt is editable, including at its start.
        (goto-char (point-max))
        (insert "hi")
        (should (equal (yrc--input-text) "hi"))
        (goto-char (1+ (marker-position yrc--input-start)))
        (insert "-")
        (should (equal (yrc--input-text) "h-i"))
        (delete-region (marker-position yrc--input-start) (point-max))
        (should (equal (yrc--input-text) ""))))))

(ert-deftest yrc-test-nick-hash ()
  (should (= (yrc--fnv1a32 "") #x811c9dc5))
  (should (= (yrc--fnv1a32 "foobar") #xbf9cf968))
  ;; The same index the CLI client gets from fnv.New32a(strings.ToLower(nick)).
  (should (= (yrc--nick-color-index "alice") 11))
  (should (= (yrc--nick-color-index "Alice") 11))
  (should (= (yrc--nick-color-index "bob") 8))
  (should (= (yrc--nick-color-index "carol") 2)))

(ert-deftest yrc-test-nick-colors ()
  (let* ((alice (yrc--event-body '((kind . "privmsg") (nick . "alice")
                                   (text . "hi"))))
         (alice-upper (yrc--event-body '((kind . "privmsg") (nick . "Alice")
                                         (text . "hi"))))
         (bob (yrc--event-body '((kind . "privmsg") (nick . "bob")
                                 (text . "hi"))))
         (me (yrc--event-body '((kind . "privmsg") (self . t) (nick . "alice")
                                (text . "hi"))))
         (alice-face (get-text-property 1 'face alice)))
    (should (equal (plist-get alice-face :foreground)
                   (aref yrc-nick-colors 11)))
    (should (eq (plist-get alice-face :inherit) 'yrc-nick-face))
    (should (equal (get-text-property 1 'face alice-upper) alice-face))
    (should (equal (plist-get (get-text-property 1 'face bob) :foreground)
                   (aref yrc-nick-colors 8)))
    (should (eq (get-text-property 1 'face me) 'yrc-my-nick-face))
    ;; Nicks in notices and actions get the same per-nick color.
    (dolist (case '(("notice" . 1) ("action" . 2)))
      (let ((body (yrc--event-body (list (cons 'kind (car case))
                                         (cons 'nick "alice")
                                         (cons 'text "hi")))))
        (should (equal (plist-get (get-text-property (cdr case) 'face body)
                                  :foreground)
                       (aref yrc-nick-colors 11)))))))

(ert-deftest yrc-test-stamp-always-has-date ()
  ;; Today's and older messages use the same timestamp format.
  (let ((re "\\`[A-Z][a-z][a-z] [0-9][0-9] [0-9][0-9]:[0-9][0-9]:[0-9][0-9]\\'"))
    (should (string-match-p re (yrc--stamp (* 1000 (float-time)))))
    (should (string-match-p re (yrc--stamp 1767225600000)))))

(provide 'yrc-test)
;;; yrc-test.el ends here
