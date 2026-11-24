.PHONY: run build test eval lint generate db-up up down tunnel tf-plan tf-apply

run:
	go run ./cmd/fitbot

build:
	go build -o bin/fitbot ./cmd/fitbot

test:
	go test ./...

# Scores tool calls against real models; needs DATABASE_URL,
# EVAL_OPENAI_API_KEY, and EVAL_MODELS (see internal/eval/eval_test.go).
eval:
	go test ./internal/eval -run TestEvalLive -count=1 -timeout 60m -v

lint:
	test -z "$$(gofmt -l .)" || (gofmt -l . && exit 1)
	go vet ./...

generate:
	docker run --rm -v "$(CURDIR):/src" -w /src sqlc/sqlc:1.29.0 generate

db-up:
	docker compose up -d db

up:
	docker compose up -d --build

down:
	docker compose down

tunnel:
	./scripts/tunnel.sh

tf-plan:
	cd infra/terraform && terraform init -input=false && terraform plan

tf-apply:
	cd infra/terraform && terraform apply
