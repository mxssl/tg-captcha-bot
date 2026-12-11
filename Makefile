BINARY_NAME=bot
CURRENT_DIR=$(shell pwd)
TAG=$(shell git describe --tags --exact-match)
DOCKER_REGISTRY=mxssl

.PHONY: all build clean lint test tidy update-deps github-release-dry github-release docker-release

all: build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ${BINARY_NAME}

clean:
	rm -f ${BINARY_NAME}

lint:
	golangci-lint run -v

test:
	go test -v ./...

tidy:
	go mod tidy

update-deps:
	go get -u -t ./...
	go mod tidy

github-release-dry:
	@echo "TAG: ${TAG}"
	goreleaser release --clean --snapshot

github-release:
	@echo "TAG: ${TAG}"
	goreleaser release --clean

# Manual fallback only; CI publishes images via .github/workflows/release.yml
docker-release:
	@echo "Registry: ${DOCKER_REGISTRY}"
	@echo "TAG: ${TAG}"
	docker buildx build --platform linux/amd64,linux/arm64 \
		--tag ${DOCKER_REGISTRY}/tg-captcha-bot:${TAG} \
		--tag ${DOCKER_REGISTRY}/tg-captcha-bot:latest \
		--push .
