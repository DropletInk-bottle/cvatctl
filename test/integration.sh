#!/usr/bin/env bash
# Run against an isolated, uniquely named fixture on the current Docker engine.
# Optional SSH aliases must loop back to this host and user for these assertions.
set -euo pipefail
bin=$(realpath "${1:?usage: bash test/integration.sh /path/to/cvatctl}")
work=$(mktemp -d)
project=cvatctltest${work##*.}
project=${project,,}
compose=(docker compose -p "$project" -f "$work/base.yaml" -f "$work/override.yaml")
cleanup() {
  if [[ -n ${test_lock:-} ]]; then docker rm "$test_lock" >/dev/null; fi
  "${compose[@]}" down -v --remove-orphans >/dev/null
  rm -rf -- "$work"
}
trap cleanup EXIT
cat > "$work/base.yaml" <<'YAML'
services:
  cvat_db:
    image: alpine:latest
    stop_grace_period: 1s
    command: ["sleep", "infinity"]
    volumes: [db:/var/lib/postgresql/data]
  cvat_server:
    image: alpine:latest
    stop_grace_period: 1s
    command: ["sleep", "infinity"]
    depends_on: [cvat_db]
    volumes: [media:/home/django/data]
volumes:
  db: {}
  media: {}
YAML
cat > "$work/override.yaml" <<'YAML'
services:
  cvat_clickhouse:
    image: alpine:latest
    stop_grace_period: 1s
    command: ["sleep", "infinity"]
    volumes: [events:/var/lib/clickhouse]
volumes:
  events: {}
YAML
"${compose[@]}" up -d --scale cvat_server=2
server=$("${compose[@]}" ps -q cvat_server | head -n1)
docker stop "$server" >/dev/null
db=$("${compose[@]}" ps -q cvat_db)
docker exec "$db" sh -ec 'cd /var/lib/postgresql/data; dd if=/dev/urandom of=payload bs=1M count=4; chmod 640 payload; chown 123:456 payload; ln payload hard; ln -s payload soft'
expected=$(docker exec "$db" sha256sum /var/lib/postgresql/data/payload)
cd /
routes=(local)
if [[ -n ${CVATCTL_TEST_STORAGE_HOST:-} && -n ${CVATCTL_TEST_CVAT_HOST:-} ]]; then
  routes+=(local-remote remote-local remote-remote)
fi
for route in "${routes[@]}"; do
  host=()
  dest="$work/backup $route"
  case "$route" in
    remote-*) host=(--cvat-host "$CVATCTL_TEST_CVAT_HOST");;
  esac
  case "$route" in
    *-remote) dest="ssh://$CVATCTL_TEST_STORAGE_HOST$dest";;
  esac
  "$bin" backup --project "$project" "${host[@]}" --to "$dest" --restart
  [[ $(docker inspect -f '{{.State.Running}}' "$server") == false ]]
  [[ $(docker inspect -f '{{.State.Running}}' "$db") == true ]]
  docker exec "$db" sh -ec 'cd /var/lib/postgresql/data; echo changed >payload; touch stale'
  "$bin" restore --project "$project" "${host[@]}" --from "$dest" --yes --restart
  [[ $(docker exec "$db" sha256sum /var/lib/postgresql/data/payload) == "$expected" ]]
  docker exec "$db" sh -ec 'cd /var/lib/postgresql/data; test ! -e stale; test "$(readlink soft)" = payload; test payload -ef hard; test "$(stat -c %u:%g:%a payload)" = 123:456:640'
  [[ $(docker inspect -f '{{.State.Running}}' "$server") == false ]]
done
"$bin" backup --project "$project" --to "$work/stopped"
[[ -z $("${compose[@]}" ps --status running -q) ]]
"$bin" restore --project "$project" --from "$work/stopped" --yes --restart
[[ -z $("${compose[@]}" ps --status running -q) ]]
docker start "$db" >/dev/null
test_lock=$(docker create --name "cvatctl-lock-$project" alpine:latest true)
if "$bin" backup --project "$project" --to "$work/busy"; then
  echo "concurrent operation unexpectedly succeeded" >&2
  exit 1
fi
[[ ! -e "$work/busy" && $(docker inspect -f '{{.State.Running}}' "$db") == true ]]
docker rm "$test_lock" >/dev/null
unset test_lock
if "$bin" backup --project "$project" -f "$work/missing.yaml" --to "$work/missing"; then
  echo "missing Compose override unexpectedly accepted" >&2
  exit 1
fi
[[ $(docker inspect -f '{{.State.Running}}' "$db") == true ]]
mkdir "$work/incompatible"
sed 's/"image_id":"[^"]*"/"image_id":"different-image"/g' "$work/stopped/manifest.json" > "$work/incompatible/manifest.json"
if "$bin" restore --project "$project" --from "$work/incompatible" --yes; then
  echo "incompatible images unexpectedly accepted" >&2
  exit 1
fi
[[ $(docker inspect -f '{{.State.Running}}' "$db") == true ]]
printf 'broken' >> "$work/stopped/cvat_events_db.tar.gz"
if "$bin" restore --project "$project" --from "$work/stopped" --yes; then
  echo "corrupt backup unexpectedly succeeded" >&2
  exit 1
fi
[[ $(docker inspect -f '{{.State.Running}}' "$db") == true ]]
echo 'CVAT Compose round trip passed'
