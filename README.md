# voidgrid-stack

A Docker Compose stack manager for one person's homelab, across several hosts. The compose files on disk say what
exists and Docker says what state it is in.

It lists every stack on each host, running or down, with its services, containers, state and health. You can run
actions on a stack or one service, read live and kept logs, edit compose and `.env` files and apply only the services
that change, check images for updates and update or roll back one service, and check stacks against rules of your own.

I wrote this using Claude. I am not a Go developer and I have not read all of it. It is a one person plus AI
project built for my own homelab, so you probably shouldn't use it. If you do anyway, read the code before
trusting it.

## Design

One image, `ghcr.io/voidgrid/voidgrid-stack`, with two roles:

- `server`: the web UI, the API and the database. One install.
- `agent`: one on each Docker host. It holds the Docker socket and the stack directories, and will run
  `docker compose`. The server dials it over mutual TLS.

## Running it

[docs/install.md](docs/install.md) lists everything to set up: ports, volumes, the Docker socket group, the join
token, single sign-on and upgrades. [deploy/docker-compose.example.yml](deploy/docker-compose.example.yml) runs both
roles on one host, [deploy/docker-compose.agent.example.yml](deploy/docker-compose.agent.example.yml) is an agent for
another host, and [deploy/.env.example](deploy/.env.example) lists what goes in `.env`. Images are published when a
version tag is pushed.

| Variable | Used by | Meaning |
| --- | --- | --- |
| `VGSTACK_LISTEN_ADDR` | server | Where it listens. Default `127.0.0.1:8800`, `0.0.0.0:8800` in the image. |
| `VGSTACK_REGISTER_ADDR` | server | Where agents register. Default `127.0.0.1:8801`, `0.0.0.0:8801` in the image. |
| `VGSTACK_DATA` | both | Directory for the database (server) or the key (agent). Default `/data`. |
| `VGSTACK_SERVER` | agent | `host:port` of the server's registration port. |
| `VGSTACK_TOKEN` | agent | The join token from the server's Hosts page. |
| `VGSTACK_AGENT_LISTEN` | agent | Where the server reaches the agent. Default `:8802`. |
| `VGSTACK_STACK_DIRS` | agent | Comma-separated stack directories, at the same paths as on the host. |
| `VGSTACK_DOCKER_SOCKET` | agent | Default `/var/run/docker.sock`. |

## Adding a host

1. Give the agent `VGSTACK_SERVER` and the join token from the Hosts page, and start it.
2. It appears under "Waiting for approval". Check that the fingerprint matches the one in the agent's log. The token
   only lets an agent ask: the fingerprint is how you know which one you are approving.
3. Set the address the server should dial, and approve.

To rebuild a host, enroll the new agent and approve it as a rebuild of the old one. After removing a host, empty its
agent's data directory before enrolling it again.

The connection is mutual TLS 1.3. The agent accepts only the server's certificate, and the server accepts only the
certificate it issued to that host. Certificates renew by themselves. Back up the server's data directory: it holds
the private CA.

## Stacks

Each agent looks in its stack directories and their immediate subfolders for `compose.yaml`, `compose.yml`,
`docker-compose.yaml` or `docker-compose.yml`. A running stack is read with the files, project name and env file its
containers record. Containers from outside the stack directories are not shown.

`docker compose config` does the parsing, without the agent's environment, so variables must come from the stack's
own `.env`. Only service names, images and profiles leave the host, not environment values. The list refreshes about
every 15 seconds.

A container with `sablier.enable=true` that has exited shows as idle.

## Actions

Each action runs `docker compose` on the stack's own files, on the agent, which names the files and project itself:
the server only says which listed stack and which action. A job belongs to the agent. It carries on if the server or
your browser goes away, and the server finds it again when it comes back. If the agent itself restarts, its jobs end
with it, and the server marks them lost.

- One job at a time for each stack. A second is refused.
- Down, redeploy, and up on a stack that is already running ask first. The others run at once.
- A job is cut off after 30 minutes. About the last 1 MiB of its output is kept on the agent, and 256 KiB on the server,
  which keeps the last 200 jobs.
- Through the API an action needs a token with the `exec` scope as well as `write`.
- Profiles set on a stack's page are kept on the server and passed to every action on that stack.

## Logs

The logs page follows a stack or one service live, with a filter, a tail length and a time range, and downloads
them. It needs only the `read` scope, and logs can hold secrets, so treat that scope accordingly. Before an action
removes or recreates containers (down, redeploy, up, apply, update, roll back), the agent keeps the last 2000 lines
or 1 MiB of each container in its data directory (private to the agent), shown as "Previous runs". It keeps 5 per
container and 50 MiB per stack, oldest first out. A container using the `none` log driver has no logs to keep.
Something run by hand outside the program, such as `docker compose down` in a shell, keeps nothing.

## Editing and applying

The stack page lists the compose files and `.env` beside them. A save keeps the previous copy on the agent first, and
shows what changed, which services would be recreated, and warns about drift (containers that no longer match the
files) and unset variables. Applying recreates only the services that changed, plus any that share a network
namespace with one, and asks you first. Removed services leave behind containers that are removed by ID after you
confirm. A save needs the `write` scope, and applying needs `exec` too. Only files that already exist can be edited.

The editor is CodeMirror 6: YAML highlighting, search, and a problems panel that shows YAML syntax errors as you
type and, a moment after you stop, what compose says of the files with your change. It is built into
`internal/web/static/editor.js` by `scripts/build-editor.sh` (versions pinned in `web/editor`); without JavaScript
the page falls back to a plain textarea. Pages carry a per-request nonce so the editor can add its styles under the
Content-Security-Policy.

The agent keeps the last 20 copies of each file. The editor lists them under "Earlier copies": open one, review the
change and save it to restore it, which keeps a copy of what it replaces. A save is refused (409) while a job runs
on the stack. A file that a container has bind mounted is written in place, so the container sees the change; other
files are replaced atomically.

## Updates

The updates page checks each service's image against its registry: a new digest for the same tag, or a newer tag of
the same shape. It asks anonymously, so private registries are not supported yet. Updating one service pulls the
image, recreates just that service and waits for it to be healthy. If it does not become healthy, the service goes
back to the old image on its own. A service can also be rolled back to what it ran before. A stack updates one
service at a time.

The Updates page lists every stack that had an update at the last check. Tick some and update them as a batch,
one service at a time, in the order shown, with stacks marked as ingress (a toggle on the stack page, kept on the
server) last. A batch takes only services whose tag now points to another image, never a newer tag or a major
version. It skips a stack that differs from its files or uses unset variables, and a service whose image changed
since the list. If an update fails or is put back, the batch stops and the rest are not run. One batch runs at a
time. A batch is kept in memory until the server restarts; the jobs it started are kept as usual. The batch needs
the `exec` scope.

The stack list shows how many services had an update when last checked. The server asks the registries every six
hours, and again after a job on the stack, never when a page is drawn.

## Rules

Rules are checks in CEL (the Common Expression Language) that are true when a stack complies. They are kept in the
database and edited on the Rules page, without a rebuild. A rule applies to each service, to the stack, to its compose
file names, or to each container. Seven come with the program: a static IP, no `ports:`, no named volumes, user
`1000:1000`, `.yaml` files only, `cap_drop: [ALL]`, and log rotation (a `json-file` container needs `max-size`, set
on the container or as the host's default). You can edit, switch off, delete and restore them, and add your own.

Each agent checks its stacks as `docker compose config` resolves them and sends back only the findings, never
values from the stack. Findings are warnings: they stop nothing. They are kept in memory with the stack list, so
they return with the next listing after a server restart, and an offline host shows the last it had. A rule that
cannot be evaluated is reported, never passed silently.

Where a rule has to be broken, waive it on the stack's page with a reason and an optional end date, for the whole
stack or one service. Waived findings are listed apart and do not count. An expired waiver stops covering, and one
that matches nothing is kept and marked. Waiving and removing are audited and need the `write` scope.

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
- `scripts/e2e.sh`: build the image and enroll a real agent in containers
- `scripts/build-editor.sh`: rebuild the editor bundle after changing `web/editor`
- `scripts/gen-proto.sh`: regenerate the gRPC code after editing `internal/proto/*.proto`
- `scripts/vet.sh`, `scripts/fmt.sh`, `scripts/lint.sh`, `scripts/lint-md.sh`
- `pre-commit install`: gitleaks on commit and push, the linters on commit
