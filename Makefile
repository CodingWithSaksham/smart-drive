SERVICES       := auth-service payment-service anti-virus-service event-service
MODEL_DIR      := services/model
GO_SERVICES    := $(addprefix services/,$(SERVICES))
DOCKER_COMPOSE := docker compose

.PHONY: all build test lint fmt vet tidy up down logs clean \
        proto gen-proto install-tools install-hooks

# Dev environment

up:
	$(DOCKER_COMPOSE) up -d
	@echo "All services running. Logs: make logs"

down:
	$(DOCKER_COMPOSE) down

logs:
	$(DOCKER_COMPOSE) logs -f --tail=50

clean:
	$(DOCKER_COMPOSE) down -v --remove-orphans

# Build

build:
ifdef SERVICE
	$(DOCKER_COMPOSE) build $(SERVICE)
else
	$(DOCKER_COMPOSE) build
endif

# Test

test: test-go test-python

test-go:
ifdef SERVICE
	cd services/$(SERVICE) && go test ./... -race -count=1 -timeout=120s
else
	@for svc in $(GO_SERVICES); do \
	    echo "=== Testing $$svc ==="; \
	    cd $$svc && go test ./... -race -count=1 -timeout=120s && cd -; \
	done
	@cd internal && go test ./... -race -count=1
	@cd tools   && go test ./... -race -count=1
endif

test-python:
	cd $(MODEL_DIR) && python -m pytest tests/ \
	    -m "not integration" \
	    -n 4 --dist=loadscope \
	    --timeout=60 -q

test-python-all:
	cd $(MODEL_DIR) && python -m pytest tests/ \
	    -n auto --dist=loadscope --timeout=60

# Lint / Format

lint: lint-go lint-python

lint-go:
	go work sync
	@for svc in $(GO_SERVICES) internal tools; do \
	    echo "Vetting $$svc"; \
	    cd $$svc && go vet ./... && cd -; \
	done

lint-python:
	cd $(MODEL_DIR) && ruff check . && ruff format --check .

fmt: fmt-go fmt-python

fmt-go:
	gofmt -w -l services/ internal/ tools/

fmt-python:
	cd $(MODEL_DIR) && ruff format . && ruff check . --fix

vet:
	@for svc in $(GO_SERVICES) internal tools; do \
	    cd $$svc && go vet ./... && cd -; \
	done

tidy:
	@for svc in $(GO_SERVICES) internal tools; do \
	    echo "=== Tidying $$svc ==="; \
	    cd $$svc && go mod tidy && cd -; \
	done
	go work sync

# Proto

proto:
	@which buf > /dev/null || (echo "Install buf: https://buf.build/docs/installation" && exit 1)
	buf generate api/proto
	cd $(MODEL_DIR) && bash scripts/compile_proto.sh
	@echo "Proto stubs generated for Go and Python"

# Tools

install-tools:
	go install github.com/bufbuild/buf/cmd/buf@latest
	go install golang.org/x/tools/cmd/goimports@latest
	pip install pre-commit ruff pytest pytest-xdist pytest-timeout
	@echo "Tools installed"

install-hooks:
	pre-commit install
	pre-commit install --hook-type pre-push
	@echo "Git hooks installed"

# New service scaffold
# Usage: make new-service NAME=media-service

new-service:
ifndef NAME
	$(error NAME is required: make new-service NAME=media-service)
endif
	@mkdir -p services/$(NAME)/{cmd,internal/{config,handler,service}}
	@echo 'module github.com/smartdrive/$(NAME)\n\ngo 1.23\n\nrequire github.com/smartdrive/internal v0.0.0' \
	    > services/$(NAME)/go.mod
	@echo "package main\n\nfunc main() {}" > services/$(NAME)/cmd/main.go
	@echo "FROM golang:1.23-alpine AS builder\nWORKDIR /app\nCOPY . .\nRUN go build -o /$(NAME) ./cmd\n\nFROM alpine:3.20\nCOPY --from=builder /$(NAME) /$(NAME)\nENTRYPOINT [\"/$(NAME)\"]" \
	    > services/$(NAME)/Dockerfile
	@echo "  ./services/$(NAME)" >> go.work
	@echo "Scaffolded services/$(NAME). Add to SERVICES in this Makefile."
