# vamanager2-gateway: holds the outbound tunnels of VAManager 2.0 nodes and proxies
# Panel and browser traffic to them. Build from the repository root:
#   docker build -f gateway/Dockerfile -t ghcr.io/vamanager2/gateway .
FROM golang:1.27.2-alpine AS builder

ARG VERSION=develop
WORKDIR /app/
COPY go.mod go.sum /app/
RUN go mod download
COPY . /app/
RUN CGO_ENABLED=0 go build \
    -ldflags="-s -w -X github.com/pterodactyl/wings/system.Version=$VERSION" \
    -trimpath \
    -o vamanager2-gateway \
    ./gateway/cmd/vamanager2-gateway \
    && mkdir -p /out/data

FROM gcr.io/distroless/static:nonroot
COPY --from=builder /app/vamanager2-gateway /usr/bin/vamanager2-gateway
# /data holds the SFTP host key; a volume mounted there starts with this owner.
COPY --from=builder --chown=65532:65532 /out/data /data
USER nonroot
EXPOSE 8081 2022
ENTRYPOINT ["/usr/bin/vamanager2-gateway"]
