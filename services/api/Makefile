BINARY   := api
CMD_PATH := ./cmd/api
MIGRATE  := ./migrations
DB_DSN   ?= $(DATABASE_URL)
# Tenant this database belongs to (SPA-14150, ADR-051 D2): 000034 stamps it on
# an unmarked database and refuses a database marked for another. "_" is the
# single nameless tenant of a deployment without SSO.
TENANT   ?= _

.PHONY: run build test lint migrate-up migrate-down tidy

run:
	go run $(CMD_PATH)/main.go

build:
	go build -o bin/$(BINARY) $(CMD_PATH)/main.go

test:
	go test ./... -race -timeout 60s

lint:
	golangci-lint run --timeout=5m ./...

tidy:
	go mod tidy

migrate-up:
	@echo "Running migrations against $$DATABASE_URL"
	@for f in $(shell ls $(MIGRATE)/*.sql | sort); do \
		echo "Applying $$f"; \
		PGOPTIONS="-c app.tenant_id=$(TENANT)" psql "$(DB_DSN)" -v ON_ERROR_STOP=1 -f $$f || exit 1; \
	done

migrate-down:
	@echo "Dropping schema (destructive!) — set DB_DSN before running"
	psql "$(DB_DSN)" -c "DROP SCHEMA public CASCADE; CREATE SCHEMA public;"
