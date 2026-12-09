.PHONY: test test-unit run db-up db-down

test:
	set -a && . ./.env && set +a && \
	export DATABASE_URL="postgres://storeflow:$${POSTGRES_PASSWORD}@127.0.0.1:5432/storeflow?sslmode=disable" && \
	cd backend && go test -v -race -p 1 ./...

test-unit:
	cd backend && DATABASE_URL= go test -v -race ./...

run:
	set -a && . ./.env && set +a && \
	export DATABASE_URL="postgres://storeflow:$${POSTGRES_PASSWORD}@127.0.0.1:5432/storeflow?sslmode=disable" && \
	cd backend && go run ./cmd/server

db-up:
	docker compose up -d

db-down:
	docker compose down