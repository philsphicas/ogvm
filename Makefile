.DEFAULT_GOAL := help
GO ?= go
VERSION ?= dev

.PHONY: help build test lint clean
help:
	@echo 'make build    Build ogvm into build/ogvm.'
	@echo 'make test     Run go vet and the tests with the race detector.'
	@echo 'make lint     Run golangci-lint.'
	@echo 'make clean    Remove build/.'

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o build/ogvm ./cmd/ogvm

test:
	$(GO) vet ./...
	$(GO) test -race ./...

lint:
	golangci-lint run ./...

clean:
	rm -rf build
