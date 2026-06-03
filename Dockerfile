# syntax=docker/dockerfile:1

# ---- build stage ----
FROM golang:1.25-alpine AS build
WORKDIR /src

# Cache dependencies first for faster rebuilds.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
# Static, stripped binary. CGO is off: this code path needs no C libraries.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/walletmon ./cmd/walletmon

# ---- runtime stage ----
# distroless/static gives us CA certificates (needed for https/wss providers),
# a non-root user, and almost no attack surface.
FROM gcr.io/distroless/static:nonroot
COPY --from=build /out/walletmon /usr/local/bin/walletmon

# State is written here; mount a volume to persist it across restarts.
WORKDIR /data
VOLUME /data
ENV WALLETMON_STATE=/data/state.json

USER nonroot:nonroot
ENTRYPOINT ["/usr/local/bin/walletmon"]
