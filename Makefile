.DEFAULT_GOAL := help
GO ?= go
VERSION ?= dev
# This checkout's commit; none outside one, as in an unpacked tarball.
COMMIT ?= $(shell test -e .git && git rev-parse --verify 'HEAD^{commit}' 2>/dev/null)
IMAGE ?= ogvm:$(VERSION)

BASE ?= $(IMAGE)

.PHONY: help build test lint image firmware-image assets clean
help:
	@echo 'make build    Build ogvm into build/ogvm.'
	@echo 'make test     Run go vet and the tests with the race detector.'
	@echo 'make lint     Run golangci-lint.'
	@echo 'make image    Build the container image (IMAGE=$(IMAGE)).'
	@echo 'make firmware-image BUNDLE=x.raucb [BASE=image]'
	@echo '              Build a local firmware image from a bundle, on BASE (by default IMAGE);'
	@echo '              it is not pushed.'
	@echo 'make assets   Install the pinned assets into ~/.cache/ogvm, to run ogvm natively.'
	@echo 'make clean    Remove build/.'

build:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "-X main.version=$(VERSION) -X main.commit=$(COMMIT)" -o build/ogvm ./cmd/ogvm

test:
	$(GO) vet ./...
	$(GO) test -race ./...

lint:
	golangci-lint run ./...

image:
	docker build -f container/Dockerfile --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t $(IMAGE) .

# The recipe takes BUNDLE and BASE from its environment, unexpanded, so that
# they stay data, whatever a file name holds, as do the IMAGE and VERSION
# that the default BASE comes from.
# Make would expand the variables given to it to export them, so they are not.
unexport BUNDLE BASE IMAGE VERSION COMMIT
firmware-image: export FW_BUNDLE := $(value BUNDLE)
firmware-image: export FW_BASE := $(if $(filter-out file,$(origin BASE)),$(value BASE),$(if $(filter-out file,$(origin IMAGE)),$(value IMAGE),ogvm:$(value VERSION)))
firmware-image:
	@test -n "$$FW_BUNDLE" || { echo 'set BUNDLE to a firmware bundle (.raucb)' >&2; exit 2; }
	sh container/firmware-image.sh "$$FW_BUNDLE" "$$FW_BASE"

assets:
	sh container/fetch-assets.sh "$${XDG_CACHE_HOME:-$$HOME/.cache}/ogvm"

clean:
	rm -rf build
