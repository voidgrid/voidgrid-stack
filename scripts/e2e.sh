#!/usr/bin/env bash
# End-to-end proof in real containers: builds the image, runs the example compose file, enrolls the
# agent and checks what the server sees. Needs Docker with Compose, curl and python3.
#
# The updates step also runs a registry (registry:2, pulled from Docker Hub) in the agent's network
# namespace, so that the agent and the Docker daemon both reach it as 127.0.0.1:$REG.
#
# The agent gets this machine's Docker socket, and only reads from it. The script starts one small
# stack of its own to be listed. Everything is temporary and removed afterwards.
set -euo pipefail
ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
IMAGE=voidgrid-stack:e2e
PROJECT="vgst-e2e-$$"
WEB="http://127.0.0.1:${E2E_PORT:-18800}"
T="$(mktemp -d)"
REG="${E2E_REGISTRY_PORT:-15000}"

compose() { docker compose -p "$PROJECT" --project-directory "$T" -f "$T/compose.yaml" -f "$T/override.yaml" "$@"; }
cleanup() {
  status=$?
  if [ "$status" -ne 0 ]; then compose logs --no-color 2>/dev/null | tail -30 || true; fi
  compose down --timeout 5 >/dev/null 2>&1 || true
  (cd "$T/stacks/$PROJECT-web" && docker compose down --remove-orphans --timeout 1) >/dev/null 2>&1 || true
  docker rm -f "$PROJECT-wrong" "$PROJECT-registry" >/dev/null 2>&1 || true
  (cd "$T/stacks/$PROJECT-upd" && docker compose down --remove-orphans --timeout 1) >/dev/null 2>&1 || true
  (cd "$T/stacks/$PROJECT-mnt" && docker compose down --remove-orphans --timeout 1) >/dev/null 2>&1 || true
  docker rmi -f "127.0.0.1:$REG/$PROJECT-app:1.0" "127.0.0.1:$REG/$PROJECT-app:1.1" >/dev/null 2>&1 || true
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
    ports: ["127.0.0.1:$REG:$REG"]
    user: "$(id -u):$(id -g)"
    security_opt: ["label=disable"]
    environment:
      VGSTACK_STACK_DIRS: $T/stacks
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
echo "VGSTACK_TOKEN=$join" >> "$T/.env"
compose up -d agent >/dev/null 2>&1
pending() { [ "$(api GET /api/v1/registrations | field 'len(d["registrations"])')" = 1 ]; }
wait_for 30 "a pending agent" pending
read -r id fingerprint <<<"$(api GET /api/v1/registrations | field 'd["registrations"][0]["id"]+" "+d["registrations"][0]["fingerprint"]')"
compose logs agent --no-color | grep "fingerprint=$fingerprint" >/dev/null || die "the fingerprint differs from the agent's log"

step "a wrong token is refused"
wrong="vgst1-$(printf 'a%.0s' $(seq 32))-${join##*-}"
docker run -d --name "$PROJECT-wrong" --network "${PROJECT}_default" --user "$(id -u)" --tmpfs "/data:uid=$(id -u)" \
  -e VGSTACK_SERVER=server:8801 -e "VGSTACK_TOKEN=$wrong" "$IMAGE" agent >/dev/null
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
  side:
    image: $IMAGE
    entrypoint: ["sleep", "600"]
    network_mode: "service:app"
  app:
    image: $IMAGE
    entrypoint: ["sh", "-c", "echo e2e-line-one; echo E2E-Line-Two; sleep 600"]
    healthcheck:
      test: ["CMD", "true"]
      interval: 1s
YAML
# The agent has VGSTACK_SERVER set; a stack must not see it.
cat > "$T/stacks/off/compose.yaml" <<'YAML'
services:
  app:
    image: "example/${VGSTACK_SERVER:-clean}"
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
snaps=$(api GET "/api/v1/log-snapshots?host=$host&project=$PROJECT-web&dir=$T/stacks/$PROJECT-web")
[ "$(field 'sorted(s["service"]+":"+s["reason"] for s in d["snapshots"] if s["reason"]=="down")' <<<"$snaps")" = "['app:down']" ] || die "down kept: $snaps"
snap_id=$(field '[s["id"] for s in d["snapshots"] if s["reason"]=="down"][0]' <<<"$snaps")
snap_q="host=$host&project=$PROJECT-web&dir=$T/stacks/$PROJECT-web"
api GET "/api/v1/log-snapshot?$snap_q&id=$snap_id" | grep 'e2e-line-one' >/dev/null || die "the kept logs lack the container's lines"
[ "$(api GET "/api/v1/log-snapshot?$snap_q&id=$snap_id&filter=line-two" | grep -c .)" = 1 ] || die "the filter on kept logs did not work"
code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$T/jar" "$WEB/api/v1/log-snapshot?$snap_q&id=../../etc/passwd")
[ "$code" = 422 ] || die "a path as a kept-logs id gave $code, want 422"
[ "$(stat -c %a "$T"/agent-data/logs/*/* | sort -u)" = 600 ] || die "kept logs are not private to the agent"
curl -sS --fail -b "$T/jar" "$WEB/stack/logs?$snap_q" | grep 'Previous runs' >/dev/null || die "the logs page does not list previous runs"
curl -sS --fail -b "$T/jar" -G --data-urlencode "host=$host" --data-urlencode "project=$PROJECT-web" --data-urlencode "dir=$T/stacks/$PROJECT-web" --data-urlencode "id=$snap_id" "$WEB/stack/logs/snapshot" | grep 'e2e-line-one' >/dev/null || die "the kept logs page lacks the lines"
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

step "files: list, preview, save and apply with real compose, backups, and scopes"
WEBDIR="$T/stacks/$PROJECT-web"
echo "GREETING=hello" > "$WEBDIR/.env"
files_ok() { api GET "/api/v1/stack-files?host=$host&project=$PROJECT-web&dir=$WEBDIR" | field '",".join(f["name"] for f in d["files"])' | grep -x 'compose.yaml,.env' >/dev/null; }
wait_for 30 "the stack's files" files_ok
# change FILE CONTENTFILE [KEY=JSON ...]: the JSON body of a preview or save, the text from a file.
change() {
  local file=$1 text=$2
  shift 2
  python3 -I - "$host" "$PROJECT-web" "$WEBDIR" "$file" "$text" "$@" <<'PY'
import json, sys
host, project, dir_, file, text, *extra = sys.argv[1:]
body = {"host": host, "project": project, "dir": dir_, "file": file, "content": open(text).read()}
for kv in extra:
    k, v = kv.split("=", 1)
    body[k] = json.loads(v)
print(json.dumps(body))
PY
}
read_file() { api GET "/api/v1/stack-file?host=$host&project=$PROJECT-web&dir=$WEBDIR&file=$1"; }
compose_json=$(read_file compose.yaml)
base=$(field 'd["hash"]' <<<"$compose_json")
field 'd["content"]' <<<"$compose_json" > "$T/compose.new"
printf '    environment:\n      GREETING: ${GREETING}\n' >> "$T/compose.new"

# side shares app's network namespace, so recreating app must take it along (--no-deps alone would strand it).
side_id() { docker inspect -f '{{.Id}}' "$PROJECT-web-side-1"; }
side_online() { docker exec "$PROJECT-web-side-1" ls /sys/class/net | grep eth0 >/dev/null; }
side_before=$(side_id)
pv=$(api POST /api/v1/stack-file/preview "$(change compose.yaml "$T/compose.new")")
[ "$(field '",".join(s["name"]+":"+s["change"] for s in d["services"])' <<<"$pv")" = "app:recreate,side:recreate" ] || die "preview services: $pv"
[ "$(field '[s.get("because") for s in d["services"] if s["name"]=="side"][0]' <<<"$pv")" = "['app']" ] || die "side was not planned as following app: $pv"
grep -F '+      GREETING: ${GREETING}' <<<"$(field 'd["diff"]' <<<"$pv")" >/dev/null || die "the diff lacks the change: $pv"
[ "$(field 'bool(d["needs_confirmation"] or d.get("error") or d.get("unset"))' <<<"$pv")" = "False" ] || die "a plain edit warned: $pv"
plan=$(field 'd["plan"]' <<<"$pv")

cp "$T/compose.new" "$T/compose.unset"; sed -i 's/${GREETING}/${E2E_NOT_SET}/' "$T/compose.unset"
bad=$(api POST /api/v1/stack-file/preview "$(change compose.yaml "$T/compose.unset")")
[ "$(field 'd["unset"]' <<<"$bad")" = "['E2E_NOT_SET']" ] && [ "$(field 'd["needs_confirmation"]' <<<"$bad")" = True ] || die "an unset variable was not flagged: $bad"
echo "services: [nonsense" > "$T/compose.broken"
broken=$(api POST /api/v1/stack-file/preview "$(change compose.yaml "$T/compose.broken")")
[ -n "$(field 'd["error"]' <<<"$broken")" ] || die "a broken file was not flagged: $broken"
code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$T/jar" -X PUT -H 'Content-Type: application/json' -d "$(change compose.yaml "$T/compose.broken" "base_hash=\"$base\"")" "$WEB/api/v1/stack-file")
[ "$code" = 422 ] || die "saving a file compose cannot read gave $code, want 422"
code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$T/jar" -X PUT -H 'Content-Type: application/json' -d "$(change compose.yaml "$T/compose.new" 'base_hash="stale"' apply=true "plan=\"$plan\"")" "$WEB/api/v1/stack-file")
[ "$code" = 409 ] || die "a stale hash gave $code, want 409"
grep GREETING "$WEBDIR/compose.yaml" >/dev/null && die "a refused save changed the file"

saved=$(api PUT /api/v1/stack-file "$(change compose.yaml "$T/compose.new" "base_hash=\"$base\"" apply=true "plan=\"$plan\"")")
id=$(field 'd["job"]["id"]' <<<"$saved")
jobs_done() { [ "$(job_status "$id")" != running ]; }
wait_for 120 "the apply job" jobs_done
[ "$(job_status "$id")" = succeeded ] || die "the apply ended as $(job_status "$id"): $(api GET "/api/v1/jobs/$id" | field 'd["output"]')"
grep -F 'GREETING: ${GREETING}' "$WEBDIR/compose.yaml" >/dev/null || die "the file was not saved"
[ "$(docker exec "$PROJECT-web-app-1" printenv GREETING)" = hello ] || die "the container was not recreated with the change"
[ "$(side_id)" != "$side_before" ] || die "side was not recreated with app"
side_online || die "side lost its network when app was recreated"
state_is running || wait_for 30 "the stack to show running" state_is running
nothing=$(api POST /api/v1/stack-file/preview "$(change compose.yaml "$WEBDIR/compose.yaml")")
[ "$(field '[s["change"] for s in d["services"]]' <<<"$nothing")" = "['unchanged', 'unchanged']" ] || die "after the apply the stack still differs from its files (compose's hash and the container's label disagree): $nothing"

copies=$(ls "$T"/agent-data/backups/*/compose.yaml.* 2>/dev/null | wc -l)
[ "$copies" = 1 ] || die "expected one copy of compose.yaml on the agent, found $copies"
[ "$(stat -c %a "$T"/agent-data/backups/*/compose.yaml.*)" = 600 ] || die "the copy is readable by others"

echo "GREETING=bye" > "$T/env.new"
env_json=$(read_file .env)
[ "$(field 'd["content"]' <<<"$env_json")" = "GREETING=hello" ] || die "the .env was not read: $env_json"
api PUT /api/v1/stack-file "$(change .env "$T/env.new" "base_hash=$(field '"\""+d["hash"]+"\""' <<<"$env_json")")" >/dev/null
# The save kept a copy of the .env as it was; it can be listed, read and opened in the editor to restore.
bk_q="host=$host&project=$PROJECT-web&dir=$WEBDIR&file=.env"
backups=$(api GET "/api/v1/stack-file/backups?$bk_q")
[ "$(field 'len(d["backups"])' <<<"$backups")" -ge 1 ] || die "no copy of the .env was listed: $backups"
bid=$(field 'd["backups"][0]["id"]' <<<"$backups")
[ "$(api GET "/api/v1/stack-file/backup?$bk_q&id=$bid" | field 'd["content"]')" = "GREETING=hello" ] || die "the kept copy does not hold what the .env was"
code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$T/jar" -G --data-urlencode "host=$host" --data-urlencode "project=$PROJECT-web" --data-urlencode "dir=$WEBDIR" --data-urlencode "file=.env" --data-urlencode "id=../../x" "$WEB/api/v1/stack-file/backup")
[ "$code" = 422 ] || die "a path as a copy's id gave $code, want 422"
curl -sS --fail -b "$T/jar" -G --data-urlencode "host=$host" --data-urlencode "project=$PROJECT-web" --data-urlencode "dir=$WEBDIR" --data-urlencode "file=.env" --data-urlencode "backup=$bid" "$WEB/stack/edit" | grep 'GREETING=hello' >/dev/null || die "the editor does not show the kept copy"
# The editor: its script is served, and the page's style policy carries the nonce it needs.
edit_page=$(curl -sS --fail -D "$T/edit.headers" -b "$T/jar" -G --data-urlencode "host=$host" --data-urlencode "project=$PROJECT-web" --data-urlencode "dir=$WEBDIR" --data-urlencode "file=.env" "$WEB/stack/edit")
grep -q '/static/editor.js' <<<"$edit_page" || die "the edit page does not load the editor"
csp_nonce=$(grep -io "style-src 'self' 'nonce-[^']*'" "$T/edit.headers" | sed "s/.*nonce-//; s/'//")
[ -n "$csp_nonce" ] && grep -q "name=\"csp-nonce\" content=\"$csp_nonce\"" <<<"$edit_page" || die "the page's nonce does not match its policy"
[ "$(curl -sS --fail "$WEB/static/editor.js" | wc -c)" -gt 100000 ] || die "the editor script is not served"
css_url=$(grep -o '/static/terminal.css?v=[0-9a-f]*' <<<"$edit_page" | head -1)
[ -n "$css_url" ] || die "the stylesheet URL has no version"
curl -sSI --fail "$WEB$css_url" | grep -qi '^cache-control:.*immutable' || die "the versioned stylesheet is not cached"
nofile=$(curl -sS --fail -b "$T/jar" -X POST -H 'Content-Type: application/json' -d "{\"host\":\"$host\",\"project\":\"$PROJECT-web\",\"dir\":\"$WEBDIR\",\"file\":\"\",\"content\":\"\"}" "$WEB/api/v1/stack-file/preview")
[ "$(field '[(s["change"], s.get("drifted", False)) for s in d["services"]]' <<<"$nofile")" = "[('recreate', True), ('recreate', False)]" ] && [ "$(field 'd["needs_confirmation"]' <<<"$nofile")" = True ] ||
  die "an .env edited on disk was not seen as drift: $nofile"
drift_plan=$(field 'd["plan"]' <<<"$nofile")
code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$T/jar" -X POST -H 'Content-Type: application/json' \
  -d "{\"host\":\"$host\",\"project\":\"$PROJECT-web\",\"dir\":\"$WEBDIR\",\"plan\":\"$drift_plan\"}" "$WEB/api/v1/stack-apply")
[ "$code" = 428 ] || die "an apply of drift without confirmation gave $code, want 428"
applied=$(api POST /api/v1/stack-apply "{\"host\":\"$host\",\"project\":\"$PROJECT-web\",\"dir\":\"$WEBDIR\",\"plan\":\"$drift_plan\",\"confirmed\":true}")
id=$(field 'd["id"]' <<<"$applied")
wait_for 120 "the drift apply job" jobs_done
[ "$(job_status "$id")" = succeeded ] || die "the drift apply ended as $(job_status "$id")"
[ "$(docker exec "$PROJECT-web-app-1" printenv GREETING)" = bye ] || die "the container did not take the new .env"
side_online || die "side lost its network when app was recreated again"

# Delete side from the file: the plan removes its container, asks first, and leaves app alone.
read_file compose.yaml | field 'd["content"]' > "$T/compose.cur"
python3 -I - "$T/compose.cur" > "$T/compose.noside" <<'PY'
import re, sys
print(re.sub(r"  side:\n(    .*\n)+", "", open(sys.argv[1]).read()), end="")
PY
grep -q side "$T/compose.noside" && die "the test could not remove side from the file"
base=$(read_file compose.yaml | field 'd["hash"]')
app_before=$(docker inspect -f '{{.Id}}' "$PROJECT-web-app-1")
pv=$(api POST /api/v1/stack-file/preview "$(change compose.yaml "$T/compose.noside")")
[ "$(field '",".join(s["name"]+":"+s["change"] for s in d["services"])' <<<"$pv")" = "app:unchanged,side:remove" ] || die "removal preview: $pv"
[ "$(field 'd["needs_confirmation"]' <<<"$pv")" = True ] || die "a removal asked for no confirmation: $pv"
plan=$(field 'd["plan"]' <<<"$pv")
code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$T/jar" -X PUT -H 'Content-Type: application/json' -d "$(change compose.yaml "$T/compose.noside" "base_hash=\"$base\"" apply=true "plan=\"$plan\"")" "$WEB/api/v1/stack-file")
[ "$code" = 428 ] || die "a removal without confirmation gave $code, want 428"
grep -q side "$WEBDIR/compose.yaml" || die "a removal that was not confirmed still saved the file"
saved=$(api PUT /api/v1/stack-file "$(change compose.yaml "$T/compose.noside" "base_hash=\"$base\"" apply=true confirmed=true "plan=\"$plan\"")")
id=$(field 'd["job"]["id"]' <<<"$saved")
wait_for 120 "the removal job" jobs_done
[ "$(job_status "$id")" = succeeded ] || die "the removal ended as $(job_status "$id"): $(api GET "/api/v1/jobs/$id" | field 'd["output"]')"
[ -z "$(docker ps -a --filter "name=^$PROJECT-web-side-1$" -q)" ] || die "side's container is still there"
[ "$(docker inspect -f '{{.Id}}' "$PROJECT-web-app-1")" = "$app_before" ] || die "app was recreated by a removal"

nos=$(api POST /api/v1/tokens '{"name":"read-write","scopes":["read","write"]}' | field 'd["secret"]')
code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $nos" -X PUT -H 'Content-Type: application/json' -d "$(change .env "$T/env.new" 'base_hash="x"')" "$WEB/api/v1/stack-file")
[ "$code" = 403 ] || die "a save without exec gave $code, want 403"
code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $readonly_token" "$WEB/api/v1/stack-file?host=$host&project=$PROJECT-web&dir=$WEBDIR&file=.env")
[ "$code" = 403 ] || die "reading a file with a read-only token gave $code, want 403"
code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $nos" "$WEB/api/v1/stack-file?host=$host&project=$PROJECT-web&dir=$WEBDIR&file=.env")
[ "$code" = 200 ] || die "reading a file with write scope gave $code, want 200"
code=$(curl -sS -o /dev/null -w '%{http_code}' -G -b "$T/jar" --data-urlencode "host=$host" --data-urlencode "project=$PROJECT-web" --data-urlencode "dir=$WEBDIR" --data-urlencode "file=../../etc/passwd" "$WEB/api/v1/stack-file")
[ "$code" = 422 ] || die "a path outside the stack gave $code, want 422"

page=$(curl -sS --fail -G -b "$T/jar" --data-urlencode "host=$host" --data-urlencode "project=$PROJECT-web" --data-urlencode "dir=$WEBDIR" --data-urlencode "file=compose.yaml" "$WEB/stack/edit")
grep '<textarea name="content"' <<<"$page" >/dev/null && grep 'GREETING' <<<"$page" >/dev/null || die "the editor page is missing"
reviewed=$(curl -sS --fail -b "$T/jar" --data-urlencode "host=$host" --data-urlencode "project=$PROJECT-web" --data-urlencode "dir=$WEBDIR" \
  --data-urlencode "file=compose.yaml" --data-urlencode "base_hash=$(field 'd["hash"]' <<<"$(read_file compose.yaml)")" --data-urlencode "eol=lf" \
  --data-urlencode "content@$T/compose.noside" "$WEB/stack/edit/review")
grep 'There is no difference' <<<"$reviewed" >/dev/null || die "the review page of an unchanged file: $reviewed"
curl -sS --fail -b "$T/jar" "$WEB/stack?host=$host&project=$PROJECT-web&dir=$WEBDIR" | grep '/stack/edit?' >/dev/null || die "the stack page does not link to its files"

step "updates: check, update, roll back, an unhealthy update, and a tag update, against a real registry"
REPO="127.0.0.1:$REG/$PROJECT-app"
docker run -d --name "$PROJECT-registry" --network "container:$PROJECT-agent-1" -e "REGISTRY_HTTP_ADDR=0.0.0.0:$REG" registry:2 >/dev/null
registry_up() { curl -sS --fail "http://127.0.0.1:$REG/v2/" >/dev/null; }
wait_for 60 "the registry" registry_up
# push_image TAG [EXTRA DOCKERFILE LINES...]: an image from ours, pushed as TAG.
# The registry has it afterwards; this host keeps the tag on what it had, as if it had not pulled yet.
push_image() {
  local tag=$1 before
  shift
  before=$(docker image inspect -f '{{.Id}}' "$REPO:$tag" 2>/dev/null || true)
  printf 'FROM %s\n%s\n' "$IMAGE" "$(printf '%s\n' "$@")" | docker build -q -t "$REPO:$tag" - >/dev/null
  docker push -q "$REPO:$tag" >/dev/null
  if [ -n "$before" ]; then docker tag "$before" "$REPO:$tag"; else docker rmi "$REPO:$tag" >/dev/null; fi
}
docker tag "$IMAGE" "$REPO:1.0"
docker push -q "$REPO:1.0" >/dev/null
UPD="$T/stacks/$PROJECT-upd"
mkdir "$UPD"
cat > "$UPD/compose.yaml" <<YAML
services:
  app:
    image: $REPO:1.0
    entrypoint: ["sh", "-c", "echo e2e-upd-line; sleep 600"]
    healthcheck:
      test: ["CMD-SHELL", "test ! -e /e2e-broken"]
      interval: 1s
YAML
(cd "$UPD" && docker compose up -d --wait) >/dev/null 2>&1 || die "could not start the update test stack"
UPDC="$PROJECT-upd-app-1"
ups_url="host=$host&project=$PROJECT-upd&dir=$UPD"
check_updates() { api GET "/api/v1/stack-updates?$ups_url"; }
upd_listed() { api GET /api/v1/stacks | field 'any(s["dir"].endswith("-upd") for s in d["hosts"][0]["stacks"])' | grep -x True >/dev/null; }
wait_for 60 "the update test stack" upd_listed
[ "$(check_updates | field 'd["services"][0]["status"]+":"+d["services"][0].get("new_tag","")')" = "current:" ] || die "a fresh image was not current: $(check_updates)"

# The tag moves on, and a newer one appears.
push_image 1.0 'LABEL e2e=moved'
push_image 1.1 'LABEL e2e=moved'
ups=$(check_updates)
[ "$(field 'd["services"][0]["status"]+":"+d["services"][0]["new_tag"]+":"+d["services"][0]["tag_file"]+":"+str(d["services"][0].get("major_jump", False))' <<<"$ups")" = "digest:1.1:compose.yaml:False" ] || die "check after the tag moved: $ups"
[ "$(api GET /api/v1/stacks | field '[s.get("updates_available", 0) for s in d["hosts"][0]["stacks"] if s["dir"].endswith("-upd")][0]')" -ge 1 ] || die "the stack list does not say an update is available"
plan=$(field 'd["services"][0]["plan"]' <<<"$ups")
orig_image=$(docker inspect -f '{{.Image}}' "$UPDC")
upd_job() { # PATH BODY: starts it, waits for it to end, sets JOB
  local out
  out=$(api POST "$1" "$2") || die "$1 was refused"
  JOB=$(field 'd["id"]' <<<"$out")
  job_ended() { [ "$(job_status "$JOB")" != running ]; }
  wait_for 240 "the job from $1" job_ended
}
upd_body() { printf '{"host":"%s","project":"%s-upd","dir":"%s","service":"app"%s}' "$host" "$PROJECT" "$UPD" "${1:+,$1}"; }

code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$T/jar" -X POST -H 'Content-Type: application/json' -d "$(upd_body '"plan":"stale"')" "$WEB/api/v1/stack-update")
[ "$code" = 409 ] || die "an update with another plan gave $code, want 409"
upd_job /api/v1/stack-update "$(upd_body "\"plan\":\"$plan\"")"
[ "$(job_status "$JOB")" = succeeded ] || die "the update ended as $(job_status "$JOB"): $(api GET "/api/v1/jobs/$JOB" | field 'd["output"]')"
[ "$(docker inspect -f '{{index .Config.Labels "e2e"}}' "$UPDC")" = moved ] || die "the container does not run the new image"
[ "$(check_updates | field 'd["services"][0]["status"]+":"+d["services"][0]["rollback_image"]' )" = "current:$REPO:1.0" ] || die "after the update: $(check_updates)"
grep "$REPO:1.0" "$UPD/compose.yaml" >/dev/null || die "a digest update changed the file"
kept=$(api GET "/api/v1/log-snapshots?$ups_url")
[ "$(field '[s["reason"] for s in d["snapshots"]]' <<<"$kept")" = "['update']" ] || die "an update did not keep the old container's logs: $kept"
api GET "/api/v1/log-snapshot?$ups_url&id=$(field 'd["snapshots"][0]["id"]' <<<"$kept")" | grep e2e-upd-line >/dev/null || die "the kept logs of the update lack the lines"

upd_job /api/v1/stack-rollback "$(upd_body)"
[ "$(job_status "$JOB")" = succeeded ] || die "the rollback ended as $(job_status "$JOB"): $(api GET "/api/v1/jobs/$JOB" | field 'd["output"]')"
[ "$(docker inspect -f '{{.Image}}' "$UPDC")" = "$orig_image" ] || die "the rollback did not bring back the old image"
check_updates | field '"rollback_image" not in d["services"][0]' | grep -x True >/dev/null || die "a rollback is still offered after it was done"

# An image that never becomes healthy is put back by the update itself.
push_image 1.0 'USER root' 'RUN touch /e2e-broken' 'USER 1000:1000'
ups=$(check_updates)
upd_job /api/v1/stack-update "$(upd_body "\"plan\":\"$(field 'd["services"][0]["plan"]' <<<"$ups")\"")"
out=$(api GET "/api/v1/jobs/$JOB" | field 'd["output"]')
[ "$(job_status "$JOB")" = failed ] && grep 'going back' <<<"$out" >/dev/null || die "an unhealthy update did not fail and go back: $(job_status "$JOB"): $out"
[ "$(docker inspect -f '{{.Image}}' "$UPDC")" = "$orig_image" ] || die "the unhealthy update was not rolled back"
api GET "/api/v1/log-snapshots?$ups_url" | field '"update-failed" in [s["reason"] for s in d["snapshots"]]' | grep -x True >/dev/null || die "a failed update did not keep the new container's logs"
[ "$(docker inspect -f '{{.State.Health.Status}}' "$UPDC")" = healthy ] || wait_for 30 "the old image to be healthy" docker exec "$UPDC" test ! -e /e2e-broken

# Taking the newer tag edits the compose file, keeping a copy, and a rollback puts it back.
ups=$(check_updates)
tag_plan=$(field 'd["services"][0]["tag_plan"]' <<<"$ups")
upd_job /api/v1/stack-update "$(upd_body "\"plan\":\"$tag_plan\",\"use_tag\":true")"
[ "$(job_status "$JOB")" = succeeded ] || die "the tag update ended as $(job_status "$JOB"): $(api GET "/api/v1/jobs/$JOB" | field 'd["output"]')"
grep "image: $REPO:1.1" "$UPD/compose.yaml" >/dev/null || die "the tag was not edited: $(cat "$UPD/compose.yaml")"
[ "$(docker inspect -f '{{index .Config.Labels "e2e"}}' "$UPDC")" = moved ] || die "the tag update did not run the new image"
ls "$T"/agent-data/backups/*-upd-*/compose.yaml.* >/dev/null 2>&1 || die "no copy of the file was kept"
upd_job /api/v1/stack-rollback "$(upd_body)"
[ "$(job_status "$JOB")" = succeeded ] || die "the tag rollback ended as $(job_status "$JOB"): $(api GET "/api/v1/jobs/$JOB" | field 'd["output"]')"
grep "image: $REPO:1.0" "$UPD/compose.yaml" >/dev/null || die "the rollback did not put the file back"
[ "$(docker inspect -f '{{.Image}}' "$UPDC")" = "$orig_image" ] || die "the tag rollback did not bring back the old image"

# A batch: the registry's 1.0 is still the broken image, so the batch stops with the old one running.
upd_stack='{"stacks":[{"host":"'"$host"'","project":"'"$PROJECT-upd"'","dir":"'"$UPD"'"}]}'
batch_ended() { [ "$(api GET "/api/v1/update-batches/$BATCH" | field 'd["status"]')" != running ]; }
run_batch() { # sets BATCH and waits for it to end
  local out
  out=$(api POST /api/v1/update-batches "$upd_stack") || die "the batch was refused"
  BATCH=$(field 'd["id"]' <<<"$out")
  wait_for 120 "the batch to end" batch_ended
}
check_updates >/dev/null
curl -sS --fail -b "$T/jar" "$WEB/updates" | grep "$PROJECT-upd" >/dev/null || die "the Updates page lacks the stack with an update"
code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $readonly_token" -X POST -H 'Content-Type: application/json' -d "$upd_stack" "$WEB/api/v1/update-batches")
[ "$code" = 403 ] || die "a batch with a read-only token gave $code, want 403"
run_batch
[ "$(api GET "/api/v1/update-batches/$BATCH" | field 'd["status"]')" = failed ] || die "a batch with a broken image did not fail: $(api GET "/api/v1/update-batches/$BATCH")"
[ "$(docker inspect -f '{{.Image}}' "$UPDC")" = "$orig_image" ] || die "the failed batch left the broken image running"

# A good image: the batch updates it, and the ingress mark shows and goes.
push_image 1.0 'LABEL e2e=batch'
check_updates >/dev/null
api PUT /api/v1/stack-ingress "{\"host\":\"$host\",\"project\":\"$PROJECT-upd\",\"dir\":\"$UPD\",\"ingress\":true}" >/dev/null
[ "$(api GET /api/v1/stacks | field '[s.get("ingress", False) for s in d["hosts"][0]["stacks"] if s["dir"].endswith("-upd")][0]')" = True ] || die "the ingress mark was not kept"
curl -sS --fail -b "$T/jar" "$WEB/updates" | grep 'ingress: goes last' >/dev/null || die "the Updates page does not show the ingress mark"
run_batch
[ "$(api GET "/api/v1/update-batches/$BATCH" | field 'd["status"]')" = succeeded ] || die "the batch did not succeed: $(api GET "/api/v1/update-batches/$BATCH")"
[ "$(docker inspect -f '{{index .Config.Labels "e2e"}}' "$UPDC")" = batch ] || die "the batch did not run the new image"
curl -sS --fail -b "$T/jar" "$WEB/updates/batch?id=$BATCH" | grep 'updated' >/dev/null || die "the batch page does not show the result"
api PUT /api/v1/stack-ingress "{\"host\":\"$host\",\"project\":\"$PROJECT-upd\",\"dir\":\"$UPD\",\"ingress\":false}" >/dev/null
api GET /api/v1/audit | grep 'batch.started' >/dev/null || die "the batch was not audited"

# Scopes and pages.
code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $nos" -X POST -H 'Content-Type: application/json' -d "$(upd_body "\"plan\":\"$plan\"")" "$WEB/api/v1/stack-update")
[ "$code" = 403 ] || die "an update without exec gave $code, want 403"
code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $readonly_token" "$WEB/api/v1/stack-updates?$ups_url")
[ "$code" = 200 ] || die "checking updates with a read-only token gave $code, want 200"
curl -sS --fail -b "$T/jar" "$WEB/stack/updates?$ups_url" | grep 'action="/stack/update"' >/dev/null || die "the updates page lacks the update button"
curl -sS --fail -b "$T/jar" "$WEB/stack?$ups_url" | grep '/stack/updates?' >/dev/null || die "the stack page does not link to updates"
docker rm -f "$PROJECT-registry" >/dev/null
(cd "$UPD" && docker compose down --timeout 1) >/dev/null 2>&1

step "a file a container has mounted is written in place, so the container sees the change"
MNT="$T/stacks/$PROJECT-mnt"
mkdir "$MNT"
echo "GREETING=one" > "$MNT/.env"
cat > "$MNT/compose.yaml" <<YAML
services:
  app:
    image: $IMAGE
    entrypoint: ["sleep", "600"]
    volumes:
      - ./.env:/mounted.env
YAML
(cd "$MNT" && docker compose up -d --wait) >/dev/null 2>&1 || die "could not start the mount test stack"
mnt_listed() { api GET /api/v1/stacks | field 'any(s["dir"].endswith("-mnt") for s in d["hosts"][0]["stacks"])' | grep -x True >/dev/null; }
wait_for 60 "the mount test stack" mnt_listed
mnt_q="host=$host&project=$PROJECT-mnt&dir=$MNT&file=.env"
mnt_json=$(api GET "/api/v1/stack-file?$mnt_q")
inode_before=$(stat -c %i "$MNT/.env")
python3 -I -c 'import json,sys; print(json.dumps({"host":sys.argv[1],"project":sys.argv[2],"dir":sys.argv[3],"file":".env","content":"GREETING=two\n","base_hash":sys.argv[4]}))' \
  "$host" "$PROJECT-mnt" "$MNT" "$(field 'd["hash"]' <<<"$mnt_json")" > "$T/mnt.json"
api PUT /api/v1/stack-file "$(cat "$T/mnt.json")" >/dev/null
[ "$(stat -c %i "$MNT/.env")" = "$inode_before" ] || die "a mounted file was replaced, not written in place"
[ "$(docker exec "$PROJECT-mnt-app-1" cat /mounted.env)" = "GREETING=two" ] || die "the container does not see the saved file"
(cd "$MNT" && docker compose down --timeout 1) >/dev/null 2>&1

step "rules: findings from real compose config, a waiver, an edit, an invalid expression"
RWEB="$T/stacks/$PROJECT-web"
rule_q="host=$host&project=$PROJECT-web&dir=$RWEB"
findings() { api GET /api/v1/stacks | field '" ".join(sorted(f["rule"]+":"+f.get("subject","") for s in d["hosts"][0]["stacks"] if s["dir"].endswith("-web") for f in s.get("findings",[])))'; }
has_user_finding() { grep -q 'user-1000:app' <<<"$(findings)"; }
wait_for 30 "findings for the web stack (last: $(findings))" has_user_finding
grep -q 'cap-drop:app' <<<"$(findings)" || die "the missing cap_drop was not found: $(findings)"
grep -q 'static-ip:app' <<<"$(findings)" || die "the missing static IP was not found: $(findings)"
if api GET /api/v1/stacks | grep -q "$PROJECT-registry-secret"; then die "a value left the host in a finding"; fi
curl -sS --fail -b "$T/jar" "$WEB/stack?$rule_q" | grep 'action="/stack/waive"' >/dev/null || die "the stack page lacks the waive form"
curl -sS --fail -b "$T/jar" "$WEB/rules" | grep 'user-1000' >/dev/null || die "the Rules page lacks the starter rules"

# An invalid expression is refused; a valid one is saved.
code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$T/jar" -X PUT -H 'Content-Type: application/json' -d '{"title":"t","scope":"service","check":"service.","message":"m","enabled":true}' "$WEB/api/v1/rules/e2e-bad")
[ "$code" = 422 ] || die "an expression that does not compile gave $code, want 422"
code=$(curl -sS -o /dev/null -w '%{http_code}' -b "$T/jar" -X PUT -H 'Content-Type: application/json' -d '{"title":"t","scope":"service","check":"1 + 1","message":"m","enabled":true}' "$WEB/api/v1/rules/e2e-bad")
[ "$code" = 422 ] || die "an expression that is not true or false gave $code, want 422"
api PUT /api/v1/rules/e2e-mine '{"title":"E2E","scope":"service","check":"!has(service.healthcheck)","message":"has a healthcheck","enabled":true}' >/dev/null
has_mine() { grep -q 'e2e-mine:app' <<<"$(findings)"; }
wait_for 30 "the new rule's finding (last: $(findings))" has_mine

# Waive one service: the finding moves; removing the waiver brings it back.
wv=$(api POST /api/v1/waivers "{\"host\":\"$host\",\"project\":\"$PROJECT-web\",\"dir\":\"$RWEB\",\"rule\":\"e2e-mine\",\"service\":\"app\",\"reason\":\"e2e\"}")
wid=$(field 'd["id"]' <<<"$wv")
! has_mine || die "a waived finding still counts"
api GET "/api/v1/stacks" | grep '"reason":"e2e"' >/dev/null || die "the waived finding is not listed with its reason"
api GET "/api/v1/audit" | grep 'waiver.created' >/dev/null || die "the waiver was not audited"
code=$(curl -sS -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $readonly_token" -X POST -H 'Content-Type: application/json' -d "{\"host\":\"$host\",\"project\":\"$PROJECT-web\",\"dir\":\"$RWEB\",\"rule\":\"e2e-mine\",\"reason\":\"x\"}" "$WEB/api/v1/waivers")
[ "$code" = 403 ] || die "waiving with a read-only token gave $code, want 403"
api DELETE "/api/v1/waivers/$wid" >/dev/null
has_mine || die "removing the waiver did not bring the finding back"
api DELETE /api/v1/rules/e2e-mine >/dev/null
gone() { ! has_mine; }
wait_for 30 "the deleted rule's findings to go" gone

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
