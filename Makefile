ifneq (,$(wildcard ./.env))
    include .env
    export
endif

.PHONY: run
run:
	@go run ./cmd/skymail-backend

.PHONY: build
build:
	@CGO_ENABLED=0 go build -o bin/skymail-backend ./cmd/skymail-backend

.PHONY: test
test:
	@go test -p 2 -count=1 ./...

# The API document (docs/): CI fails when it differs from the code.
.PHONY: docs
docs:
	@go tool swag init --v3.1 -d ./ -g cmd/skymail-backend/main.go -o docs

.PHONY: db
db:
	@docker compose -f compose.dev.yml up -d

.PHONY: create-migration
create-migration:
	migrate create -dir ./db/migrations -ext sql -tz Europe/Istanbul rename_me
