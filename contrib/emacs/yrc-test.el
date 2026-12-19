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

(provide 'yrc-test)
;;; yrc-test.el ends here
