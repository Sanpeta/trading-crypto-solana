# trading-crypto-solana — common tasks. Run `make` to list them.
SERVICES   := solana-scanner risk-guard solana-executor position-manager dashboard recorder
GO_SVCS    := solana-executor position-manager dashboard recorder
RUST_SVCS  := risk-guard solana-scanner
# -it is for the commands that keep running. The others, above all the kill
# switch, must also work from scripts and over ssh, where there is no terminal.
REDIS_CLI  := docker exec -it solana-redis redis-cli
REDIS_DO   := docker exec solana-redis redis-cli
DAYS       := 7
PORT       := $(or $(DASHBOARD_PORT),8080)

.DEFAULT_GOAL := help
.PHONY: help setup pull up up-dry build down logs ps dashboard demo demo-clean watch-decisions watch-trades positions pause resume limits limits-reset report psql lint test

help: ## List available targets
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2}'

setup: ## Create every .env from its .env.example (never overwrites)
	@test -f .env || cp .env.example .env
	@for s in $(SERVICES); do test -f $$s/.env || { cp $$s/.env.example $$s/.env; echo "created $$s/.env"; }; done
	@echo "→ fill in your RPC URLs and Jupiter API key, then: make pull up"

pull: ## Pull the prebuilt images from GHCR
	docker compose pull

up: ## Start everything (uses local/pulled images, builds if missing)
	docker compose up -d
	@echo "→ dashboard: http://localhost:$(PORT)"

up-dry: ## Start with the executor forced into DRY_RUN (whatever solana-executor/.env says)
	docker compose -f docker-compose.yml -f docker-compose.dry-run.yml up -d
	@echo "→ DRY_RUN forced · dashboard: http://localhost:$(PORT)"

build: ## Build all images from source
	docker compose build

down: ## Stop everything (keeps Redis data)
	docker compose down

logs: ## Follow the logs of every service
	docker compose logs -f --tail=100

ps: ## Show service status
	docker compose ps

dashboard: ## Open the dashboard in the browser
	@open http://localhost:$(PORT) 2>/dev/null || xdg-open http://localhost:$(PORT)

demo: ## Publish sample events + demo positions (run with only redis + dashboard up)
	scripts/demo-events.sh --seed-positions

demo-clean: ## Remove the demo positions
	scripts/demo-events.sh --clean

watch-decisions: ## Stream every risk decision
	$(REDIS_CLI) SUBSCRIBE trade_decisions

watch-trades: ## Stream fills and failed trades
	$(REDIS_CLI) SUBSCRIBE trade_fills trade_errors

positions: ## List open positions
	$(REDIS_DO) SMEMBERS positions

pause: ## Kill switch: stop buying now (open positions can still be sold)
	$(REDIS_DO) SET control:paused 1

resume: ## Buy again after `make pause`
	$(REDIS_DO) DEL control:paused

limits: ## Show the purchases counted by the account limits
	@echo "live:"; $(REDIS_DO) HVALS guard:trades
	@echo "paper:"; $(REDIS_DO) HVALS guard:trades:dry

limits-reset: ## Forget those purchases (e.g. after selling by hand)
	$(REDIS_DO) DEL guard:trades guard:trades:dry

report: ## Is the risk filter choosing well? (DAYS=7)
	@docker exec recorder recorder report -days $(DAYS)

psql: ## Open the database with everything that was recorded
	docker exec -it solana-postgres psql -U solana solana

lint: ## go vet + cargo clippy
	@for s in $(GO_SVCS); do (cd $$s && go vet ./...) || exit 1; done
	@for s in $(RUST_SVCS); do (cd $$s && cargo clippy --locked) || exit 1; done

test: ## go test + cargo test (recorder: set TEST_DATABASE_URL and TEST_REDIS_ADDR to run all)
	@for s in $(GO_SVCS); do (cd $$s && go test ./...) || exit 1; done
	@for s in $(RUST_SVCS); do (cd $$s && cargo test --locked) || exit 1; done
