# Everything here is a thin wrapper, so the commands also work without make.

TEST_DATABASE_URL ?= postgres://postgres:password@localhost:5432/postgres
TEST_REDIS_ADDR ?= localhost:6379
export TEST_DATABASE_URL TEST_REDIS_ADDR

.PHONY: deps run migrate test cover lint build load safeguards

# Postgres and Redis, in Docker
deps:
	docker compose up -d --wait

migrate:
	go run ./cmd/seatswift migrate

run:
	go run ./cmd/seatswift api

build:
	go build -o bin/ ./cmd/...

# A flash sale against two fresh processes on a throwaway database
load: build
	bin/loadgen -spawn 2 -db $(TEST_DATABASE_URL) -redis $(TEST_REDIS_ADDR)

# Removes one safeguard at a time and checks that a test notices
safeguards:
	go run ./scripts/safeguards

test:
	go test -race -timeout 5m ./...

cover:
	go test -coverpkg=./internal/... -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

lint:
	test -z "$$(gofmt -l .)"
	go vet ./...
