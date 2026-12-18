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

(provide 'yrc-test)
;;; yrc-test.el ends here
