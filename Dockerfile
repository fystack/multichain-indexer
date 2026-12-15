# ============================
# Builder stage
# ============================
FROM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS builder

# Set working directory
WORKDIR /app

# Install minimal dependencies
RUN apk add --no-cache git ca-certificates

# Copy go mod files and download deps
COPY go.mod go.sum ./
RUN go mod download && go mod verify

# Copy full source
COPY . .

# Build static binary (Buildx will inject TARGETOS and TARGETARCH)
ARG TARGETOS
ARG TARGETARCH

RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags='-w -s -extldflags "-static"' \
    -o indexer ./cmd/indexer/main.go


# ============================
# Runtime stage
# ============================
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

WORKDIR /app
COPY --from=builder /app/indexer /app/indexer
USER 65532:65532

EXPOSE 8080

ENTRYPOINT ["/app/indexer"]
CMD ["index"]
