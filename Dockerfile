# Build stage.
#
# There is no codegen: templates are inline in web.go and datastar.js is loaded
# from a CDN, so this is a plain compile.
FROM golang:1.25 AS builder

WORKDIR /src

# Warm the module cache before copying the source, so edits to Go files do not
# re-download dependencies.
COPY go.mod go.sum ./
RUN go mod download

COPY *.go ./

RUN CGO_ENABLED=0 GOOS=linux go build -ldflags="-w -s" -o /bin/kalshi-real-time .

# Runtime stage.
#
# The Kalshi private key is deliberately not here. It arrives at runtime through
# KALSHI_PRIVATE_KEY, from a Kubernetes secret; baking a credential into a layer
# would publish it to anyone who can pull the image.
FROM debian:bookworm-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && rm -rf /var/lib/apt/lists/*

WORKDIR /app
COPY --from=builder /bin/kalshi-real-time /app/kalshi-real-time

EXPOSE 8080

ENTRYPOINT ["/app/kalshi-real-time"]
