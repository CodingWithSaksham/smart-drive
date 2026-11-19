SERVICES       := auth-service payment-service anti-virus-service event-service
MODEL_DIR      := services/model
GO_SERVICES    := $(addprefix services/,$(SERVICES))

# SERVICES is the roadmap, not an inventory: payment-service and anti-virus-
# service are named in the Caddyfile and are coming, and the two roots below
# held shared Go code and tooling in the layout this repo grew out of. Running
# a target over a directory that is not here fails the whole loop — `make
# test-go` stopped at the first missing service and never reached event-service
# — so the loops below iterate these instead: the same lists, filtered to what
# this checkout actually has. Add a service to SERVICES and it is picked up
# automatically; until the directory exists, nothing tries to enter it.
PRESENT_GO     := $(wildcard $(GO_SERVICES))
PRESENT_ROOTS  := $(wildcard internal tools)

# Compose: every service dir owns a self-contained docker-compose.yml with its
# deps inline. up/build run the files chained one at a time under the shared
# project smartdrive — a single merged `-f` run would resolve every build
# context to the repo root instead of each service dir. Infra definitions are
# byte-identical across files, so later files reuse already-running containers.
COMPOSE_FILES  := docker-compose.yml $(wildcard services/*/docker-compose.yml) frontend/docker-compose.yml
PROJECT        := docker compose -p smartdrive

.PHONY: all build test lint fmt vet tidy up down logs clean \
        proto gen-proto install-tools install-hooks

# Dev environment

up:
	@for f in $(COMPOSE_FILES); do \
	    echo "=== up $$f ==="; \
	    $(PROJECT) -f $$f up -d || exit 1; \
	done
	@echo "All services running. Logs: make logs"

down:
	$(PROJECT) $(addprefix -f ,$(COMPOSE_FILES)) down

logs:
	$(PROJECT) $(addprefix -f ,$(COMPOSE_FILES)) logs -f --tail=50

config:
	$(PROJECT) $(addprefix -f ,$(COMPOSE_FILES)) config

clean:
	$(PROJECT) $(addprefix -f ,$(COMPOSE_FILES)) down -v --remove-orphans

# Build

build:
	@for f in $(COMPOSE_FILES); do \
	    echo "=== build $$f ==="; \
	    $(PROJECT) -f $$f build $(if $(SERVICE),$(SERVICE),) || exit 1; \
	done

# Test

test: test-go test-python

test-go:
ifdef SERVICE
	cd services/$(SERVICE) && go test ./... -race -count=1 -timeout=120s
else
	@for svc in $(PRESENT_GO); do \
	    echo "=== Testing $$svc ==="; \
	    ( cd $$svc && go test ./... -race -count=1 -timeout=120s ) || exit 1; \
	done
	@for dir in $(PRESENT_ROOTS); do \
	    echo "=== Testing $$dir ==="; \
	    ( cd $$dir && go test ./... -race -count=1 ) || exit 1; \
	done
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
	@for svc in $(PRESENT_GO) $(PRESENT_ROOTS); do \
	    echo "Vetting $$svc"; \
	    ( cd $$svc && go vet ./... ) || exit 1; \
	done

lint-python:
	cd $(MODEL_DIR) && ruff check . && ruff format --check .

fmt: fmt-go fmt-python

fmt-go:
	gofmt -w -l services/ $(PRESENT_ROOTS)

fmt-python:
	cd $(MODEL_DIR) && ruff format . && ruff check . --fix

vet:
	@for svc in $(PRESENT_GO) $(PRESENT_ROOTS); do \
	    ( cd $$svc && go vet ./... ) || exit 1; \
	done

tidy:
	@for svc in $(PRESENT_GO) $(PRESENT_ROOTS); do \
	    echo "=== Tidying $$svc ==="; \
	    ( cd $$svc && go mod tidy ) || exit 1; \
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
