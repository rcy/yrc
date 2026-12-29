watch:
	air

# The server reads its settings from the environment (yrc server start
# --help). For local runs, put them in .env (not committed), e.g.
# YRC_TOKEN=change-me.
run:
	set -a; [ ! -f .env ] || . ./.env; set +a; go run ./cmd/yrc server start

# Emacs package tests. yrc.el needs websocket.el; point WEBSOCKET at the
# directory it is in if it isn't in ~/.emacs.d/elpa.
EMACS ?= emacs
WEBSOCKET ?= $(firstword $(wildcard $(HOME)/.emacs.d/elpa/websocket-*))
.PHONY: test test-go test-emacs
test: test-go test-emacs

test-go:
	go test ./...

test-emacs:
	"$(EMACS)" -Q --batch -L "$(WEBSOCKET)" -L contrib/emacs -l yrc-test -f ert-run-tests-batch-and-exit

install:
	go install ./cmd/yrc
