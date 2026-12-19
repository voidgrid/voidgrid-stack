# syntax=docker/dockerfile:1

# One image for both roles: `server` (the default) and `agent`.

# Test toolchain shared by the image build and scripts/test.sh. gcc and
# musl-dev are only for `-race` (cgo).
FROM golang:1.27-alpine AS testenv
RUN apk add --no-cache gcc musl-dev

# Tests gate the image: a failing vet or test fails the build.
FROM testenv AS builder
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum* ./
RUN go mod download
COPY . .
RUN go vet ./...
RUN go test -race ./...
RUN CGO_ENABLED=0 go build -trimpath \
    -ldflags="-s -w -X github.com/voidgrid/voidgrid-stack/internal/version.Version=${VERSION}" \
    -o /out/voidgrid-stack ./cmd/voidgrid-stack

# The agent runs `docker compose`. The CLI and the plugin come from the official image, pinned by tag, so
# their versions only change when this line does.
FROM docker:29-cli AS dockercli

FROM alpine:3.22
RUN apk add --no-cache ca-certificates
COPY --from=dockercli /usr/local/bin/docker /usr/local/bin/docker
COPY --from=dockercli /usr/local/libexec/docker/cli-plugins/docker-compose /usr/local/libexec/docker/cli-plugins/docker-compose
COPY --from=builder /out/voidgrid-stack /usr/local/bin/voidgrid-stack
RUN addgroup -g 1000 voidgrid && \
    adduser -D -H -u 1000 -G voidgrid voidgrid && \
    mkdir -p /data && chown 1000:1000 /data
USER 1000:1000
ENV VGSTACK_LISTEN_ADDR=0.0.0.0:8800 VGSTACK_REGISTER_ADDR=0.0.0.0:8801
VOLUME ["/data"]
EXPOSE 8800 8801 8802
# No HEALTHCHECK here: only the server listens. The example compose file sets the server's.
ENTRYPOINT ["/usr/local/bin/voidgrid-stack"]
CMD ["server"]
