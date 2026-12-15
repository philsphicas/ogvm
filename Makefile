.DEFAULT_GOAL := help
GO ?= go
VERSION ?= dev
IMAGE ?= ogvm:$(VERSION)

.PHONY: help build test lint image assets clean
help:
	@echo 'make build    Build ogvm into build/ogvm.'
	@echo 'make test     Run go vet and the tests with the race detector.'
	@echo 'make lint     Run golangci-lint.'
	@echo 'make image    Build the container image (IMAGE=$(IMAGE)).'
	@echo 'make assets   Install the pinned assets into ~/.cache/ogvm, to run ogvm natively.'
	@echo 'make clean    Remove build/.'

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION)" -o build/ogvm ./cmd/ogvm

test:
	$(GO) vet ./...
	$(GO) test -race ./...

lint:
	golangci-lint run ./...

image:
	docker build -f container/Dockerfile --build-arg VERSION=$(VERSION) -t $(IMAGE) .

assets:
	sh container/fetch-assets.sh "$${XDG_CACHE_HOME:-$$HOME/.cache}/ogvm"

clean:
	rm -rf build
