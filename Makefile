watch:
	air

# The server reads its settings from the environment (yrc server start
# --help). For local runs, put them in .env (not committed), e.g.
# YRC_TOKEN=change-me.
run:
	set -a; [ ! -f .env ] || . ./.env; set +a; go run ./cmd/yrc server start
