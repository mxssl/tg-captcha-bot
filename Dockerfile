# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine3.25@sha256:373193bcdbf03ded14f4fce730caddd5fd877bebf719d7829c50a75589e45c8d AS builder

ARG TARGETOS
ARG TARGETARCH

WORKDIR /src

# Download dependencies first to leverage layer caching
COPY go.mod go.sum ./
RUN go mod download && go mod verify

COPY *.go ./

# Static, reproducible, stripped binary
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
	go build -trimpath -ldflags="-s -w" -o /out/bot .

# Minimal runtime: no shell, no package manager, runs as non-root (65532)
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

WORKDIR /
COPY --from=builder /out/bot /bot
COPY --chown=nonroot:nonroot config.toml /config.toml

USER nonroot:nonroot
ENTRYPOINT ["/bot"]
