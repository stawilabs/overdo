.PHONY: tests format vet docker-setup docker-stop lint build baml-generate

BINARY_NAME=overdo
IMAGE_REGISTRY=ghcr.io/stawi-org
GIT_SHA=$(shell git rev-parse --short HEAD 2>/dev/null || echo "dev")
VERSION=$(shell git describe --tags --always 2>/dev/null || echo "dev")

tests:
	go test ./... -v -coverprofile=coverage.out

format:
	find . -name '*.go' -not -path './baml_client/*' -exec goimports -w {} +
	golangci-lint run --fix

fmt:
	go fmt ./...

vet:
	go vet ./...

lint:
	golangci-lint run --timeout=5m

build: format vet tests
	CGO_ENABLED=0 go build -trimpath -o bin/$(BINARY_NAME) ./apps/default/cmd/main.go

baml-generate:
	cd baml_src && baml-cli generate

docker-setup:
	docker compose up -d --remove-orphans --force-recreate

docker-stop:
	docker compose down

docker-reset:
	docker compose down -v

build-image:
	docker build -t $(IMAGE_REGISTRY)/overdo:$(GIT_SHA) \
		--build-arg VERSION=$(VERSION) \
		--build-arg REVISION=$(GIT_SHA) \
		--build-arg BUILDTIME=$(shell date -u +%Y-%m-%dT%H:%M:%SZ) \
		--build-arg REPOSITORY=$(IMAGE_REGISTRY)/overdo \
		-f apps/default/Dockerfile .
