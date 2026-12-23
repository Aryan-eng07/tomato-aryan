.PHONY: help build test test-race lint fmt tidy up down migrate seed run-api run-worker run-all sim-g2 sim-eval300 evalcheck docker-build

GO ?= go
BINARY ?= bin/tomato
DATABASE_URL ?= postgres://tomato:tomato@localhost:5432/tomato?sslmode=disable
REDIS_URL ?= redis://localhost:6379/0
BASE_URL ?= http://localhost:8080

help:
	@echo "Targets: build test test-race lint fmt tidy up down migrate seed run-api run-worker run-all sim-g2 sim-eval300 evalcheck docker-build"

build:
	$(GO) build -o $(BINARY) ./cmd/tomato
	$(GO) build -o bin/simulator ./cmd/simulator
	$(GO) build -o bin/evalcheck ./cmd/evalcheck

tidy:
	$(GO) mod tidy

fmt:
	gofmt -s -w .

lint:
	$(GO) vet ./...
	@which golangci-lint >/dev/null 2>&1 && golangci-lint run || echo "golangci-lint not installed; ran go vet"

test:
	$(GO) test ./...

test-race:
	$(GO) test -race -count=1 ./...

test-race-g1:
	$(GO) test -race -count=20 ./test/race/...

up:
	docker compose up -d --build

down:
	docker compose down -v

migrate:
	DATABASE_URL=$(DATABASE_URL) REDIS_URL=$(REDIS_URL) $(GO) run ./cmd/tomato migrate

seed: migrate
	DATABASE_URL=$(DATABASE_URL) REDIS_URL=$(REDIS_URL) $(GO) run ./cmd/tomato seed

run-api:
	PROCESS_MODE=api DATABASE_URL=$(DATABASE_URL) REDIS_URL=$(REDIS_URL) $(GO) run ./cmd/tomato api

run-worker:
	PROCESS_MODE=worker DATABASE_URL=$(DATABASE_URL) REDIS_URL=$(REDIS_URL) $(GO) run ./cmd/tomato worker

run-all:
	PROCESS_MODE=all DATABASE_URL=$(DATABASE_URL) REDIS_URL=$(REDIS_URL) $(GO) run ./cmd/tomato all

sim-g2:
	$(GO) run ./cmd/simulator --base-url $(BASE_URL) --profile g2

sim-eval300:
	$(GO) run ./cmd/simulator --base-url $(BASE_URL) --profile eval300

evalcheck:
	$(GO) run ./cmd/evalcheck --base-url $(BASE_URL) --bonus

docker-build:
	docker build -t tomato-live:latest .
