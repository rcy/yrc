watch:
	air

# yrcd reads its settings from the environment (yrcd -h). For local runs,
# put them in .env (not committed), e.g. YRC_TOKEN=change-me.
run:
	set -a; [ ! -f .env ] || . ./.env; set +a; go run ./cmd/yrcd
