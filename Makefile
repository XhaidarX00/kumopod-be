.PHONY: run build tidy up down

tidy:
	go mod tidy

run:
	go run ./cmd/api

build:
	go build -o bin/kumopod-api ./cmd/api

up:
	docker compose up -d --build

down:
	docker compose down
