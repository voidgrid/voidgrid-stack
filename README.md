# voidgrid-stack

A Docker Compose stack manager for one person's homelab, across several hosts. The compose files on disk say what
exists and Docker says what state it is in.

**Nothing is managed yet.** The server has its database and an empty home page, and the agent waits. Sign-in is
not built, so keep the server's port on localhost.

I wrote this using Claude. I am not a Go developer and I have not read all of it. It is a one person plus AI
project built for my own homelab, so you probably shouldn't use it. If you do anyway, read the code before
trusting it.

## Design

One image, `ghcr.io/voidgrid/voidgrid-stack`, with two roles:

- `server`: the web UI, the API and the database. One install.
- `agent`: one on each Docker host. It will hold the Docker socket and the stack directories and run
  `docker compose`. The server dials it over mutual TLS.

## Running it

[deploy/docker-compose.example.yml](deploy/docker-compose.example.yml) runs both roles. Images are published when
a version tag is pushed.

| Variable | Used by | Meaning |
| --- | --- | --- |
| `VGST_LISTEN_ADDR` | server | Where it listens. Default `127.0.0.1:8800`, `0.0.0.0:8800` in the image. |
| `VGST_DATA` | server | Directory for the SQLite database. Default `/data`. |

## Development

Everything runs in Docker, so no Go toolchain is needed on the host:

- `scripts/build.sh`: build `bin/voidgrid-stack`
- `scripts/test.sh`: `go test -race ./...`
- `scripts/vet.sh`, `scripts/fmt.sh`, `scripts/lint.sh`, `scripts/lint-md.sh`
- `pre-commit install`: gitleaks on commit and push, the linters on commit
