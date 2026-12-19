# Installing voidgrid-stack

One image, `ghcr.io/voidgrid/voidgrid-stack`, runs as the **server** (web UI, API, database) or as an **agent** (one on
each Docker host). Run one server, and one agent for every host you want to manage, including the server's own.

Only pre-release tags exist so far, so there is no `latest` yet: use a version tag such as `v0.1.0-rc2`.

## What you need

- Docker with the Compose plugin on every host.
- A way to reach the web port over HTTPS, such as a reverse proxy. Sign-in works over plain HTTP, but cookies are only
  marked `Secure` when the request arrived over HTTPS (directly, or as `X-Forwarded-Proto: https` from your proxy).
- Clocks that agree within a minute or so on the server and the agents: the connection between them is mutual TLS.
- The stacks you want to manage in directories on each host, each with a `compose.yaml` (or `compose.yml`,
  `docker-compose.yaml`, `docker-compose.yml`), directly in the directory or in a subfolder of it.

## Ports

| Port | Role | Who connects | Publish it |
| --- | --- | --- | --- |
| 8800 | server, web UI and API | you, and API clients | to your reverse proxy only (the example binds `127.0.0.1`) |
| 8801 | server, agent registration | agents, to enrol | only to the hosts that run agents; not needed if the only agent is on the server's own host |
| 8802 | agent | the server | to the server only; not needed for an agent on the server's own host if the server reaches it by service name |

## Server

Files: [docker-compose.example.yml](../deploy/docker-compose.example.yml) and [.env.example](../deploy/.env.example).

1. Make the data directory, owned by the container's user (1000:1000). It holds the database and the private CA that
   signs agents' certificates, so back it up and keep it private:

   ```sh
   mkdir -p data && sudo chown 1000:1000 data
   ```

1. Start the server alone: `docker compose up -d server`. The first start prints a setup token:
   `docker compose logs server`.
1. Open the web address and go to `/setup`. Enter the token and **write down the recovery codes** it shows. They are
   the way back in if single sign-on breaks.
1. Put it behind HTTPS before using it for real.

Server settings, all environment variables:

| Variable | Default | Meaning |
| --- | --- | --- |
| `VGSTACK_LISTEN_ADDR` | `127.0.0.1:8800`; the image sets `0.0.0.0:8800` | where the web UI and API listen |
| `VGSTACK_REGISTER_ADDR` | `127.0.0.1:8801`; the image sets `0.0.0.0:8801` | where agents register |
| `VGSTACK_DATA` | `/data` | the data directory: mount a volume here |

Mount `/data` as a volume owned by 1000:1000, or the server cannot start. The server never touches the Docker socket
and needs no stack directories.

### Single sign-on (optional)

Under Settings, add an OpenID Connect provider. Everything is entered there, not in the environment:

| Field | Meaning |
| --- | --- |
| Issuer URL | the provider's issuer, for example `https://auth.example.com` |
| Client ID and secret | from the provider |
| Redirect URL | the address you register with the provider: your public web address plus `/auth/callback`. Settings shows it ready to copy, built from the address you are using; behind a proxy, check it is your public one |
| Allowed email addresses | comma-separated, at least one. Only these can sign in |

Register the redirect URL with the provider first, then fill in the rest.
Without SSO you can still sign in with a recovery code. If nobody can sign in, run
`docker compose exec server voidgrid-stack recover` and follow what it prints.

## Agents

Files for the server's own host: the `agent` service in the same compose file. For any other host:
[docker-compose.agent.example.yml](../deploy/docker-compose.agent.example.yml) and [.env.example](../deploy/.env.example).

An agent holds the Docker socket and your stack directories, and runs `docker compose` itself. **Access to the Docker
socket is as good as root on that host.**

1. Make its data directory, owned by 1000:1000. It holds the agent's key and certificate: lose it and you enrol the
   host again.

   ```sh
   mkdir -p agent-data && sudo chown 1000:1000 agent-data
   ```

1. Create `.env` from `.env.example` and set:
   - `DOCKER_GID`: the group that owns the socket, from `stat -c %g /var/run/docker.sock`. The agent runs as 1000:1000
     and gets socket access through this group.
   - `VGSTACK_TOKEN`: the join token from the server's Hosts page.
1. Set the agent's environment (see below), start it, and approve it on the server (see "Adding a host").

Agent settings:

| Variable | Default | Meaning |
| --- | --- | --- |
| `VGSTACK_SERVER` | none, required | `host:port` of the server's registration port (8801), as reachable from this host |
| `VGSTACK_TOKEN` | none, required | the join token. It only lets an agent ask to join; you approve it |
| `VGSTACK_STACK_DIRS` | none | comma-separated stack directories |
| `VGSTACK_AGENT_LISTEN` | `:8802` | where the server reaches the agent |
| `VGSTACK_DATA` | `/data` | the agent's data directory: key, certificate, kept logs, file copies |
| `VGSTACK_DOCKER_SOCKET` | `/var/run/docker.sock` | the Docker socket inside the container |

Volumes an agent needs:

| Mount | Why |
| --- | --- |
| `./agent-data:/data` | its identity, and what it keeps (kept logs, copies of saved files, update records) |
| `/var/run/docker.sock:/var/run/docker.sock` | to run Docker and Compose |
| each stack directory, **at the same path as on the host**, read-write | compose runs inside the container and records these paths in the containers it makes, so they must match the host's. The user 1000 must be able to read and write the files |

Notes:

- On a host where Docker enforces SELinux (Fedora and similar), the agent also needs `security_opt: [label=disable]`
  for the socket.
- An agent only manages stacks inside its stack directories. Containers made elsewhere are not shown.
- The example drops all capabilities, sets `no-new-privileges`, and runs as 1000:1000. Keep that.

## Adding a host

1. The agent appears under "Waiting for approval" on the Hosts page. Check that the fingerprint shown matches the one in
   the agent's log (`docker compose logs agent`). The token only lets an agent ask; the fingerprint is how you know
   which one you are approving.
1. Set the address the **server** should dial, as the server sees it: `agent:8802` for an agent in the same compose
   project, otherwise `<host name or IP>:8802`. Approve.
1. The host shows as online once the server has reached it. A host that never does is nearly always the address, the
   8802 port not being reachable from the server, or the clocks.

To rebuild a host, enrol the new agent and approve it as a rebuild of the old one. After removing a host, empty its
agent's data directory before enrolling it again.

## API tokens

Under API tokens you can create tokens for scripts: `Authorization: Bearer vgst_...`, on `/api/` only. The API is
described at `/api/v1/openapi.json`. Scopes: `read` (lists, logs), `write` (edit files, rules, waivers), and `exec`
(anything that changes what runs: actions, applies, updates). Reading a file's content needs `write`, since files hold
secrets; logs need only `read`.

## Upgrading

Change the image tag on the server and on every agent and run `docker compose up -d`. Update the server first: it
migrates its database on start. Keep the server and agents on the same version.

Before an upgrade, copy the server's data directory: it holds the database and the CA.

## Checking it works

- The server's compose healthcheck is `http://127.0.0.1:8800/healthz`.
- The Hosts page shows each host's Docker and Compose versions and whether each stack directory is readable and
  writable. If a directory shows as not writable, saving files from the editor will fail: fix the owner (1000:1000) or
  the mode on the host.
- Stacks appear on the Stacks page within about 15 seconds of the host coming online.
