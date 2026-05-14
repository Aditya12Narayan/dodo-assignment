# syntax=docker/dockerfile:1.7

# ─── build stage ──────────────────────────────────────────────────────────────
FROM golang:1.25-alpine AS build
WORKDIR /src

# Cache deps before sources for faster rebuilds.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Produce two static binaries. CGO off keeps the runtime image to scratch
# territory; we use alpine anyway for the timezone db and certs.
ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0
RUN GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -ldflags='-s -w' -o /out/api      ./cmd/api  \
 && GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -ldflags='-s -w' -o /out/mockpsp  ./cmd/mockpsp

# ─── runtime stage ────────────────────────────────────────────────────────────
FROM alpine:3.20
RUN apk add --no-cache ca-certificates curl tzdata
RUN adduser -D -u 10001 app
WORKDIR /app
COPY --from=build /out/api      /app/api
COPY --from=build /out/mockpsp  /app/mockpsp
USER app

# Default entry is the API; mockpsp overrides command in docker-compose.
ENTRYPOINT ["/app/api"]
