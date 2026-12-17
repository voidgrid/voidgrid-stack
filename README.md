# voidgrid-stack

A Docker Compose stack manager for one person's homelab, across several hosts. The compose files on disk say what
exists and Docker says what state it is in.

**Nothing is managed yet.** The server has sign-in, API tokens and an audit log. An agent can register and waits
for approval, which is not built.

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
| `VGST_REGISTER_ADDR` | server | Where agents register. Default `127.0.0.1:8801`, `0.0.0.0:8801` in the image. |
| `VGST_DATA` | both | Directory for the database (server) or the key (agent). Default `/data`. |
| `VGST_SERVER` | agent | `host:port` of the server's registration port. |
| `VGST_TOKEN` | agent | The join token from the server's Hosts page. |
| `VGST_AGENT_LISTEN` | agent | Where the server will reach the agent. Default `:8802`. |

## Signing in

The first start logs a setup token. Open `/setup`, enter it, and record the recovery codes it shows. Then, under
Settings, you can add an OIDC provider. At least one allowed email address is required.

If nobody can sign in, run `docker compose exec server voidgrid-stack recover` and follow what it prints. It
removes the recovery codes and sessions, and keeps the OIDC settings and API tokens.

API tokens work on `/api/` only, as `Authorization: Bearer vgst_...`. The description of the API is at
`/api/v1/openapi.json`.

## Development

Everything runs in Docker, so no Go toolchain is needed on the host:

- `scripts/build.sh`: build `bin/voidgrid-stack`
- `scripts/test.sh`: `go test -race ./...`
- `scripts/gen-proto.sh`: regenerate the gRPC code after editing `internal/proto/*.proto`
- `scripts/vet.sh`, `scripts/fmt.sh`, `scripts/lint.sh`, `scripts/lint-md.sh`
- `pre-commit install`: gitleaks on commit and push, the linters on commit
