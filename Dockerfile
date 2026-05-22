# Build stage
FROM golang:1.23-alpine AS builder
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download || true
COPY *.go ./
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o /docker-iscsi-plugin .

# Runtime stage — minimal image with required tools
FROM alpine:3.20
RUN apk add --no-cache open-iscsi blkid findmnt e2fsprogs xfsprogs btrfs-progs
COPY --from=builder /docker-iscsi-plugin /usr/local/bin/docker-iscsi-plugin
# Managed plugins expect the socket at /run/docker/plugins/
RUN mkdir -p /run/docker/plugins
ENTRYPOINT ["/usr/local/bin/docker-iscsi-plugin", "--socket", "/run/docker/plugins/iscsi.sock", "--state", "/var/lib/docker/plugins/docker-iscsi/state.json", "--mount-base", "/var/lib/docker-volumes/docker-iscsi"]
