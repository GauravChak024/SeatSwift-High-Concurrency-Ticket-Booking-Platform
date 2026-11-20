# Everything here is a thin wrapper, so the commands also work without make.

TEST_DATABASE_URL ?= postgres://postgres:password@localhost:5432/postgres
export TEST_DATABASE_URL

.PHONY: deps run migrate test cover lint

deps:
	docker compose up -d --wait

migrate:
	go run ./cmd/seatswift migrate

run:
	go run ./cmd/seatswift api

test:
	go test -race -timeout 5m ./...

cover:
	go test -coverpkg=./internal/... -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

lint:
	test -z "$$(gofmt -l .)"
	go vet ./...
