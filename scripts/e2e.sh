#!/usr/bin/env bash
# End-to-end proof in real containers: builds the image, runs the example compose file, enrolls the
# agent and checks what the server sees. Needs Docker with Compose, curl and python3.
#
# The agent gets this machine's Docker socket, and only reads from it. The script starts one small
# stack of its own to be listed. Everything is temporary and removed afterwards.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
IMAGE=voidgrid-stack:e2e
PROJECT="vgst-e2e-$$"
WEB="http://127.0.0.1:${E2E_PORT:-18800}"
T="$(mktemp -d)"

compose() { docker compose -p "$PROJECT" --project-directory "$T" -f "$T/compose.yaml" -f "$T/override.yaml" "$@"; }
cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then compose logs --no-color 2>/dev/null | tail -30 || true; fi
  compose down --timeout 5 >/dev/null 2>&1 || true
  (cd "$T/stacks/$PROJECT-web" && docker compose down --timeout 1) >/dev/null 2>&1 || true
  docker rm -f "$PROJECT-wrong" >/dev/null 2>&1 || true
  rm -rf "$T"
}
trap cleanup EXIT

step() { printf '== %s\n' "$*"; }
die() { printf 'FAILED: %s\n' "$*" >&2; exit 1; }
# api METHOD PATH [JSON], signed in.
api() { curl -sS --fail -b "$T/jar" -X "$1" ${3:+-H 'Content-Type: application/json' -d "$3"} "$WEB$2"; }
# field 'python expression over d' reads JSON from stdin.
field() { python3 -I -c 'import json,sys; d=json.load(sys.stdin); print(eval(sys.argv[1]))' "$1"; }
# wait_for SECONDS DESCRIPTION COMMAND...
wait_for() {
  local deadline=$((SECONDS + $1)) what=$2
  shift 2
  until "$@" >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$deadline" ] || die "timed out waiting for $what"
    sleep 1
  done
}

step "build the image"
docker build -q --build-arg VERSION=v0.0.0-e2e -f "$ROOT/deploy/docker/Dockerfile" -t "$IMAGE" "$ROOT" >/dev/null

mkdir "$T/data" "$T/agent-data" "$T/stacks"
cp "$ROOT/deploy/docker-compose.example.yml" "$T/compose.yaml"
cat > "$T/override.yaml" <<YAML
services:
  server:
    image: $IMAGE
    user: "$(id -u):$(id -g)"
    ports: !override ["127.0.0.1:${E2E_PORT:-18800}:8800"]
  agent:
    image: $IMAGE
    user: "$(id -u):$(id -g)"
    security_opt: ["label=disable"]
    environment:
      VGST_STACK_DIRS: $T/stacks
    volumes: !override
      - $T/agent-data:/data
      - /var/run/docker.sock:/var/run/docker.sock
      - $T/stacks:$T/stacks
YAML
echo "DOCKER_GID=$(stat -c %g /var/run/docker.sock)" > "$T/.env"

step "start the server and finish setup"
compose up -d --wait server >/dev/null 2>&1 || die "the server did not become healthy"
setup=$(compose logs server --no-color | grep -o 'setup_token=[a-z2-7]*' | tail -1 | cut -d= -f2)
curl -sS --fail -c "$T/jar" --data-urlencode "token=$setup" "$WEB/setup" >/dev/null
join=$(api GET /api/v1/join-token | field 'd["token"]')

step "start the agent; it waits for approval"
echo "VGST_TOKEN=$join" >> "$T/.env"
compose up -d agent >/dev/null 2>&1
pending() { [ "$(api GET /api/v1/registrations | field 'len(d["registrations"])')" = 1 ]; }
wait_for 30 "a pending agent" pending
read -r id fingerprint <<<"$(api GET /api/v1/registrations | field 'd["registrations"][0]["id"]+" "+d["registrations"][0]["fingerprint"]')"
compose logs agent --no-color | grep "fingerprint=$fingerprint" >/dev/null || die "the fingerprint differs from the agent's log"

step "a wrong token is refused"
wrong="vgst1-$(printf 'a%.0s' $(seq 32))-${join##*-}"
docker run -d --name "$PROJECT-wrong" --network "${PROJECT}_default" --user "$(id -u)" --tmpfs "/data:uid=$(id -u)" \
  -e VGST_SERVER=server:8801 -e "VGST_TOKEN=$wrong" "$IMAGE" agent >/dev/null
refused() { docker logs "$PROJECT-wrong" 2>&1 | grep 'wrong join token' >/dev/null; }
wait_for 30 "the refusal" refused
pending || die "the wrong token added a registration"
docker rm -f "$PROJECT-wrong" >/dev/null

step "approve; the host comes online"
host=$(api POST "/api/v1/registrations/$id/approve" '{"name":"e2e","address":"agent:8802"}' | field 'd["id"]')
online() { [ "$(api GET /api/v1/hosts | field 'd["hosts"][0]["online"]')" = True ]; }
wait_for 90 "the host to come online" online
api GET /api/v1/hosts | field '"agent %s, Docker %s, Compose %s" % tuple(d["hosts"][0]["report"].get(k) or d["hosts"][0]["report"].get(k.replace("version","error")) for k in ("version","docker_version","compose_version"))'
api GET /api/v1/hosts | field 'd["hosts"][0]["report"]["docker_version"] and d["hosts"][0]["report"]["compose_version"]' >/dev/null ||
  die "Docker or Compose was not reached"
[ "$(api GET /api/v1/hosts | field '[(s["readable"], s["writable"]) for s in d["hosts"][0]["report"]["stack_dirs"]]')" = "[(True, True)]" ] ||
  die "the stack directory is not readable and writable"

step "stacks are listed: a running one, a down one and a broken one"
# Its project is named after its directory, as compose does without -p.
mkdir "$T/stacks/$PROJECT-web" "$T/stacks/off" "$T/stacks/broken"
cat > "$T/stacks/$PROJECT-web/compose.yaml" <<YAML
services:
  app:
    image: $IMAGE
    entrypoint: ["sh", "-c", "echo e2e-line-one; echo E2E-Line-Two; sleep 600"]
    healthcheck:
      test: ["CMD", "true"]
      interval: 1s
YAML
# The agent has VGST_SERVER set; a stack must not see it.
cat > "$T/stacks/off/compose.yaml" <<'YAML'
services:
  app:
    image: "example/${VGST_SERVER:-clean}"
    environment:
      SECRET: e2e-secret-value
YAML
echo "services: [nonsense" > "$T/stacks/broken/compose.yaml"
(cd "$T/stacks/$PROJECT-web" && docker compose up -d --wait) >/dev/null 2>&1 ||
  die "could not start the test stack"
states() {
  api GET /api/v1/stacks | field '" ".join(sorted(s["dir"].rsplit("/",1)[1]+":"+s["state"]+(":error" if s.get("error") else "") for s in d["hosts"][0]["stacks"]))'
}
listed() { [ "$(states)" = "broken:down:error off:down $PROJECT-web:running" ]; }
wait_for 60 "the three stacks (last: $(states))" listed
all=$(api GET /api/v1/stacks)
grep '"example/clean"' <<<"$all" >/dev/null || die "the agent's environment reached a stack"
if grep e2e-secret-value <<<"$all" >/dev/null; then die "an environment value left the host"; fi
curl -sS --fail -b "$T/jar" "$WEB/stacks" | grep "$PROJECT-web" >/dev/null || die "the Stacks page lacks the stack"
curl -sS --fail -b "$T/jar" "$WEB/containers?q=healthy" | grep "$PROJECT-web-app-1" >/dev/null || die "the Containers page lacks the container"

step "actions on the stack: stop, start, restart a service, redeploy, down, up"
stack_json() { printf '{"host":"%s","project":"%s-web","dir":"%s/stacks/%s-web","action":"%s"%s}' "$host" "$PROJECT" "$T" "$PROJECT" "$1" "${2:+,\"service\":\"$2\"}"; }
job_status() { api GET "/api/v1/jobs/$1" | field 'd["job"]["status"]'; }
stack_state() { api GET /api/v1/stacks | field '[s["state"] for s in d["hosts"][0]["stacks"] if s["dir"].endswith("-web")][0]'; }
# run ACTION [SERVICE]: starts the job, waits for it, and for the stack list to catch up.
run() {
  local id
  id=$(api POST /api/v1/jobs "$(stack_json "$@")" | field 'd["id"]')
  jobs_ended() { [ "$(job_status "$id")" != running ]; }
  wait_for 120 "the $1 job" jobs_ended
  [ "$(job_status "$id")" = succeeded ] || die "the $1 job ended as $(job_status "$id"): $(api GET "/api/v1/jobs/$id" | field 'd["output"]')"
  JOB=$id
}
state_is() { [ "$(stack_state)" = "$1" ]; }
run stop;      wait_for 30 "the stack to show stopped" state_is stopped
run start;     wait_for 30 "the stack to show running" state_is running
run restart app
run redeploy &
redeploying=$!
sleep 2
busy=$(curl -sS -o /dev/null -w '%{http_code}' -b "$T/jar" -X POST -H 'Content-Type: application/json' -d "$(stack_json stop)" "$WEB/api/v1/jobs")
wait "$redeploying" || die "the redeploy failed"
[ "$busy" = 409 ] || die "a second job on a busy stack gave $busy, want 409"
api GET "/api/v1/jobs/$JOB" | field 'd["output"]' | grep -i container >/dev/null || die "the job printed nothing from compose"
run down;      wait_for 30 "the stack to show down" state_is down
run up;        wait_for 30 "the stack to show running" state_is running
api GET /api/v1/jobs | field 'len(d["jobs"])' | grep -x '[6-9]' >/dev/null || die "the jobs are not listed"

step "the pages ask first, and a token without exec is refused"
form() { curl -sS -b "$T/jar" -o "$T/out" -w '%{http_code}' --data-urlencode "host=$host" --data-urlencode "project=$PROJECT-web" \
  --data-urlencode "dir=$T/stacks/$PROJECT-web" --data-urlencode "action=$1" "${@:2}" "$WEB/jobs"; }
[ "$(form down)" = 200 ] || die "down did not show a page"
grep 'removes the containers' "$T/out" >/dev/null || die "down did not ask for confirmation"
state_is running || die "down ran without confirmation"
[ "$(form restart)" = 303 ] || die "restart should run at once"
sleep 1
nox=$(api POST /api/v1/tokens '{"name":"no-exec","scopes":["read","write"]}' | field 'd["secret"]')
code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $nox" -X POST -H 'Content-Type: application/json' -d "$(stack_json stop)" "$WEB/api/v1/jobs")
[ "$code" = 403 ] || die "a token without exec gave $code, want 403"
settled() { ! api GET /api/v1/jobs | field 'any(j["status"]=="running" for j in d["jobs"])' | grep True >/dev/null; }
wait_for 60 "the restart to end" settled
curl -sS --fail -b "$T/jar" "$WEB/jobs" | grep 'restart' >/dev/null || die "the Jobs page lacks the job"

step "logs: tail, filter, one service, follow, a stopped stack, read scope, the page and a download"
logs() { curl -sS --fail -G -b "$T/jar" --data-urlencode "host=$host" --data-urlencode "project=$PROJECT-web" \
  --data-urlencode "dir=$T/stacks/$PROJECT-web" "$@" "$WEB/api/v1/logs"; }
has_lines() { logs "$@" | grep e2e-line-one >/dev/null; }
wait_for 30 "the first log lines" has_lines
all=$(logs)
grep -i 'e2e-line-two' <<<"$all" | grep -E '[0-9]{4}-[0-9]{2}-[0-9]{2}T' >/dev/null || die "log lines lack Docker's time: $all"
[ "$(logs --data-urlencode tail=1 | grep -c .)" = 1 ] || die "tail=1 did not give one line"
only=$(logs --data-urlencode filter=LINE-TWO)
grep -i 'e2e-line-two' <<<"$only" >/dev/null && ! grep e2e-line-one <<<"$only" >/dev/null || die "the filter kept the wrong lines: $only"
logs --data-urlencode service=app --data-urlencode since=1h | grep e2e-line-one >/dev/null || die "one service, since an hour ago, gave no lines"
[ -z "$(logs --data-urlencode until=1h)" ] || die "logs until an hour ago should be empty"
code=$(curl -sS -o /dev/null -w '%{http_code}' -G -b "$T/jar" --data-urlencode "host=$host" --data-urlencode "project=$PROJECT-web" \
  --data-urlencode "dir=$T/stacks/$PROJECT-web" --data-urlencode "service=--all" "$WEB/api/v1/logs")
[ "$code" = 422 ] || die "a flag as the service gave $code, want 422"
followed=$(logs --data-urlencode follow=true --max-time 4 2>/dev/null || true)
grep e2e-line-one <<<"$followed" >/dev/null || die "follow gave no lines"
run stop; wait_for 30 "the stack to show stopped" state_is stopped
has_lines || die "a stopped stack's logs were not readable"
run start; wait_for 30 "the stack to show running" state_is running
readonly_token=$(api POST /api/v1/tokens '{"name":"read-only","scopes":["read"]}' | field 'd["secret"]')
code=$(curl -sS -o /dev/null -w '%{http_code}' -G -H "Authorization: Bearer $readonly_token" --data-urlencode "host=$host" \
  --data-urlencode "project=$PROJECT-web" --data-urlencode "dir=$T/stacks/$PROJECT-web" "$WEB/api/v1/logs")
[ "$code" = 200 ] || die "a read-only token gave $code for logs, want 200"
page=$(curl -sS --fail -G -b "$T/jar" --data-urlencode "host=$host" --data-urlencode "project=$PROJECT-web" \
  --data-urlencode "dir=$T/stacks/$PROJECT-web" "$WEB/stack/logs")
grep 'id="logs-output"' <<<"$page" >/dev/null || die "the logs page is missing"
logs --data-urlencode download=true -D "$T/headers" >/dev/null
grep -i "content-disposition: attachment; filename=\"$PROJECT-web.log\"" "$T/headers" >/dev/null || die "the download has no file name"
curl -sS --fail -b "$T/jar" "$WEB/stack?host=$host&project=$PROJECT-web&dir=$T/stacks/$PROJECT-web" | grep '/stack/logs?' >/dev/null ||
  die "the stack page does not link to its logs"

step "both restart and find each other again"
before=$(api GET /api/v1/hosts | field 'd["hosts"][0]["last_seen"]')
compose restart >/dev/null 2>&1
seen_again() { [ "$(api GET /api/v1/hosts | field 'd["hosts"][0]["last_seen"]')" != "$before" ] && online; }
wait_for 90 "the host after a restart" seen_again

step "a stopped agent shows as offline"
compose stop agent >/dev/null 2>&1
offline() { ! online; }
wait_for 90 "the host to go offline" offline

step "remove the host"
api DELETE "/api/v1/hosts/$host" >/dev/null
[ "$(api GET /api/v1/hosts | field 'len(d["hosts"])')" = 0 ] || die "the host is still listed"

echo "e2e: OK"
