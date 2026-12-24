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

KEYCLOAK_DIR := $(DEV_STACK_DIR)/keycloak
KEYCLOAK_COMPOSE_CMD := docker compose -f $(KEYCLOAK_DIR)/docker-compose.keycloak.yml $(if $(wildcard $(DEV_STACK_ENV)),--env-file $(DEV_STACK_ENV),)
KEYCLOAK_PORT ?= 8180
DASHBOARD_ORIGIN ?= http://localhost:5173

DEMO_COMPOSE_CMD := docker compose -f $(DEV_STACK_DIR)/docker-compose.demo.yml

.PHONY: help verify-structure dev-up dev-down dev-status dev-logs dev-keycloak-up dev-keycloak-down demo-up demo-down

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

dev-keycloak-up: ## Start local sign-in/sign-up (Keycloak + Mailpit, Task 34) and set up the fddp realm
	@$(KEYCLOAK_COMPOSE_CMD) up -d
	@echo "Waiting for Keycloak on http://localhost:$(KEYCLOAK_PORT) ..."
	@for i in $$(seq 1 120); do curl -sf http://localhost:$(KEYCLOAK_PORT)/realms/master/.well-known/openid-configuration >/dev/null && break; sleep 2; done
	@KC=http://localhost:$(KEYCLOAK_PORT) KC_ADMIN_PW=$${KEYCLOAK_ADMIN_PASSWORD:-fddp_keycloak_admin_local_only} REALM=fddp \
	  ORIGIN=$(DASHBOARD_ORIGIN) DASHBOARD_SECRET=fddp_dashboard_local_only ACCOUNTS_SECRET=fddp_accounts_local_only \
	  VERIFY_EMAIL=true SMTP_HOST=mailpit SMTP_PORT=1025 python3 $(KEYCLOAK_DIR)/setup_realm.py

dev-keycloak-down: ## Stop local sign-in/sign-up (Keycloak data volume preserved)
	@$(KEYCLOAK_COMPOSE_CMD) down

demo-up: ## Start the whole platform with sample data (Task 41); Ctrl+C stops it
	@$(DEMO_COMPOSE_CMD) up

demo-down: ## Remove the demo's containers (its data is kept)
	@$(DEMO_COMPOSE_CMD) --profile full down
