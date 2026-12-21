# -----------------------------------------------------------------------------
# Feature Drift Detection Platform — root Makefile
#
# Phase 0 scope so far: scaffolding verification (Task 1) and the local
# dev infrastructure stack (Task 3). Targets for building, running, or
# testing actual services are added as each service is implemented in
# later tasks and must not be added here prematurely.
# -----------------------------------------------------------------------------

.DEFAULT_GOAL := help

DEV_STACK_DIR := tools/local-dev-stack
DEV_STACK_COMPOSE := $(DEV_STACK_DIR)/docker-compose.yml
DEV_STACK_ENV := $(DEV_STACK_DIR)/.env
DEV_COMPOSE_CMD := docker compose -f $(DEV_STACK_COMPOSE) $(if $(wildcard $(DEV_STACK_ENV)),--env-file $(DEV_STACK_ENV),)

.PHONY: help verify-structure dev-up dev-down dev-status dev-logs

help: ## Show available targets
	@echo "Feature Drift Detection Platform — available targets:"
	@echo ""
	@grep -E '^[a-zA-Z_-]+:.*?## .*$$' $(MAKEFILE_LIST) | sort | awk 'BEGIN {FS = ":.*?## "}; {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}'

verify-structure: ## Verify the monorepo directory structure matches EDD §25
	@bash tools/verify-structure.sh

dev-up: ## Start the local dev infrastructure stack (Postgres, TimescaleDB, Kafka, Redis, MinIO)
	@$(DEV_COMPOSE_CMD) up -d

dev-down: ## Stop the local dev infrastructure stack (volumes preserved)
	@$(DEV_COMPOSE_CMD) down

dev-status: ## Show status/health of the local dev infrastructure stack
	@$(DEV_COMPOSE_CMD) ps

dev-logs: ## Follow logs from the local dev infrastructure stack
	@$(DEV_COMPOSE_CMD) logs -f
